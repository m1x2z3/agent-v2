// Package auth 提供密码、凭证、登录保护与认证服务；通过最小 Store 接口读取身份，不直接处理 HTTP。
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

var (
	ErrInvalidUsername     = errors.New("auth: invalid username")
	ErrInvalidPassword     = errors.New("auth: invalid password")
	ErrInvalidPasswordHash = errors.New("auth: invalid password hash")
	ErrPasswordRandom      = errors.New("auth: password salt generation failed")
)

const (
	passwordMemory     = 19 * 1024 // 内存成本单位为 KiB，此处为 19 MiB。
	passwordIterations = 2         // 遍历内存的迭代次数，不是运行秒数。
	passwordThreads    = 1         // 算法并行度，不是允许同时登录的请求数。
	passwordSaltBytes  = 16        // 每次生成哈希时使用的新随机盐长度。
	passwordKeyBytes   = 32        // 原始哈希输出长度，不是编码后的字符数。
	// 前缀保存算法、版本及成本，必须与上面的计算参数保持一致。
	passwordPrefix = "$argon2id$v=19$m=19456,t=2,p=1$"
	// 16/32 字节经无填充 Base64 编码后分别占 22/43 个字符。
	passwordSaltChars = 22
	passwordKeyChars  = 43
	passwordHashChars = len(passwordPrefix) + passwordSaltChars + 1 + passwordKeyChars

	// 合法编码的合成占位值，不是真实账号凭据。只用于完成等成本计算，
	// 调用入口永远丢弃比较结果，不能因为占位值碰巧匹配而授予访问权限。
	placeholderPasswordHash = passwordPrefix +
		"AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
)

// NormalizeUsername 返回可作为数据库精确查询键的小写 ASCII 用户名。
func NormalizeUsername(input string) (string, error) {
	if !utf8.ValidString(input) {
		return "", ErrInvalidUsername
	}
	username := strings.TrimSpace(input)
	if len(username) < 3 || len(username) > 64 {
		return "", ErrInvalidUsername
	}
	// 必须先拒绝非 ASCII 再转小写，避免 Unicode 大小写映射改变账号身份。
	for i := 0; i < len(username); i++ {
		if username[i] < '!' || username[i] > '~' {
			return "", ErrInvalidUsername
		}
	}
	return strings.ToLower(username), nil
}

// ValidatePassword 不修剪空白、不归一化 Unicode，字符按 Unicode 码点计数。
func ValidatePassword(password string) error {
	if len(password) > 512 || !utf8.ValidString(password) {
		return ErrInvalidPassword
	}
	n := utf8.RuneCountInString(password)
	if n < 15 || n > 128 {
		return ErrInvalidPassword
	}
	return nil
}

// HashPassword 生成固定参数的 Argon2id 哈希；返回值敏感，禁止记录或回显。
// 返回完整的“算法与参数$盐$哈希结果”字符串，供调用方写入 users.password_hash，
// 本函数本身不操作数据库，也不是将明文密码直接编码保存。
func HashPassword(password string) (string, error) {
	return hashPassword(password, rand.Reader)
}

func hashPassword(password string, random io.Reader) (string, error) {
	if err := ValidatePassword(password); err != nil {
		return "", err
	}
	salt := make([]byte, passwordSaltBytes)
	// 每次使用新随机盐，使相同密码也能生成不同的存储哈希，避免共用预计算结果。
	// 盐会随哈希一起保存，验证时需要复用；必须读满，不回退到固定盐，
	// 也不附带可能含敏感信息的随机源错误。
	if random == nil {
		return "", ErrPasswordRandom
	}
	if _, err := io.ReadFull(random, salt); err != nil {
		return "", ErrPasswordRandom
	}
	// IDKey 执行 Argon2id：输入密码、盐、迭代次数、内存成本、并行度和输出长度。
	// 时间与内存成本用于提高批量猜密码的代价；结果是 32 字节，不是可解密的密文。
	key := argon2.IDKey([]byte(password), salt, passwordIterations, passwordMemory,
		passwordThreads, passwordKeyBytes)
	// Base64 只把二进制盐和哈希转成可存储的文本，不提供加密保护。
	// 拼接结果包含验证所需参数，但不包含明文密码。
	return passwordPrefix + base64.RawStdEncoding.EncodeToString(salt) + "$" +
		base64.RawStdEncoding.EncodeToString(key), nil
}

// VerifyPassword 区分密码不匹配与损坏的存储哈希；后者不能伪装成普通登录失败。
// password 是本次输入的明文，encoded 是保存的完整哈希字符串。
// 验证通过返回 true,nil；合法输入但密码不匹配返回 false,nil；格式异常返回错误。
func VerifyPassword(password, encoded string) (bool, error) {
	if err := ValidatePassword(password); err != nil {
		return false, err
	}
	// 在分配或昂贵计算之前限制总长度和完整参数，不采用存储值指定的成本。
	// 仅接受本模块生成的规范编码，不兼容其他算法或历史参数。
	if len(encoded) != passwordHashChars || !strings.HasPrefix(encoded, passwordPrefix) {
		return false, ErrInvalidPasswordHash
	}
	body := encoded[len(passwordPrefix):]
	if body[passwordSaltChars] != '$' {
		return false, ErrInvalidPasswordHash
	}
	// 解码得到的是当初的盐和哈希结果，不是解密得到原密码。
	salt, err := decodePasswordPart(body[:passwordSaltChars], passwordSaltBytes)
	if err != nil {
		return false, err
	}
	expected, err := decodePasswordPart(body[passwordSaltChars+1:], passwordKeyBytes)
	if err != nil {
		return false, err
	}
	// 验证必须使用保存的盐和相同参数，不能重新生成随机盐。
	// 相同输入会得到相同结果，因此重新计算即可判断密码是否匹配，无需还原密码。
	actual := argon2.IDKey([]byte(password), salt, passwordIterations, passwordMemory,
		passwordThreads, passwordKeyBytes)
	// 两边长度已固定；恒定时间比较避免耗时暴露从哪个字节开始不匹配。
	return subtle.ConstantTimeCompare(actual, expected) == 1, nil
}

func decodePasswordPart(encoded string, size int) ([]byte, error) {
	value, err := base64.RawStdEncoding.Strict().DecodeString(encoded)
	// 标准库允许跳过换行；重新编码比较同时拒绝换行和非规范形式。
	if err != nil || len(value) != size || base64.RawStdEncoding.EncodeToString(value) != encoded {
		return nil, ErrInvalidPasswordHash
	}
	return value, nil
}

// VerifyPlaceholderPassword 供不存在账号的分支执行等参数校验，不返回认证成功标志。
// nil 只代表计算完成；调用方仍必须拒绝不存在的账号。
func VerifyPlaceholderPassword(password string) error {
	_, err := VerifyPassword(password, placeholderPasswordHash)
	return err
}
