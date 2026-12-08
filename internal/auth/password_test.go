package auth

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/argon2"
)

const testPassword = "synthetic-password-123"

func TestPasswordRoundTrip(t *testing.T) {
	first, err := HashPassword(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	second, err := HashPassword(testPassword)
	if err != nil || first == second {
		t.Fatal("相同密码必须使用不同随机盐")
	}
	for _, tc := range []struct {
		password string
		match    bool
	}{{testPassword, true}, {"wrong-password-123", false}, {" " + testPassword, false}} {
		ok, err := VerifyPassword(tc.password, first)
		if err != nil || ok != tc.match {
			t.Fatal("密码匹配结果不符合预期")
		}
	}
	if err := VerifyPlaceholderPassword(testPassword); err != nil {
		t.Fatal(err)
	}
	for _, encoded := range []string{
		"", first + "x", strings.Replace(first, "m=19456", "m=99999", 1),
		strings.Replace(first, "argon2id", "argon2i", 1),
		first[:len(first)-1] + "=", first[:len(first)-1] + "\n",
		passwordPrefix + strings.Repeat("!", passwordSaltChars) + "$" + strings.Repeat("A", passwordKeyChars),
	} {
		if ok, err := VerifyPassword(testPassword, encoded); ok || !errors.Is(err, ErrInvalidPasswordHash) {
			t.Fatal("损坏哈希未被拒绝")
		}
	}
	if _, err := hashPassword(testPassword, bytes.NewReader(make([]byte, 15))); !errors.Is(err, ErrPasswordRandom) {
		t.Fatal("短随机源未被拒绝")
	}
	if _, err := hashPassword(testPassword, nil); !errors.Is(err, ErrPasswordRandom) {
		t.Fatal("空随机源未被拒绝")
	}
}

func TestCredentialInputBounds(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{" AbC ", "abc"}, {"A!Z", "a!z"}, {strings.Repeat("A", 64), strings.Repeat("a", 64)},
	} {
		got, err := NormalizeUsername(tc.input)
		if err != nil || got != tc.want {
			t.Fatal("用户名规范化错误")
		}
	}
	for _, input := range []string{"ab", strings.Repeat("a", 65), "a b", "中文名", "ab\x00", "abc\xff"} {
		if _, err := NormalizeUsername(input); !errors.Is(err, ErrInvalidUsername) {
			t.Fatal("无效用户名被接受")
		}
	}
	for _, input := range []string{strings.Repeat("a", 15), strings.Repeat(" ", 15), strings.Repeat("界", 128), strings.Repeat("𠮷", 128)} {
		if err := ValidatePassword(input); err != nil {
			t.Fatal("合法边界被拒绝")
		}
	}
	for _, input := range []string{strings.Repeat("a", 14), strings.Repeat("a", 129), strings.Repeat("𠮷", 129), testPassword + "\xff"} {
		if err := ValidatePassword(input); !errors.Is(err, ErrInvalidPassword) {
			t.Fatal("无效密码被接受")
		}
	}
}

func TestPasswordFixedParametersAndCanonicalEncoding(t *testing.T) {
	salt := bytes.Repeat([]byte{1}, 16)
	hash, err := hashPassword(testPassword, bytes.NewReader(salt))
	if err != nil {
		t.Fatal(err)
	}
	reference := argon2.IDKey([]byte(testPassword), salt, 2, 19456, 1, 32)
	want := "$argon2id$v=19$m=19456,t=2,p=1$" + base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(reference)
	if hash != want {
		t.Fatal("固定算法参数不符合契约")
	}
	for _, encoded := range []string{
		hash[:len(passwordPrefix)+passwordSaltChars] + "!" + hash[len(passwordPrefix)+passwordSaltChars+1:],
		hash[:len(hash)-1] + "!", strings.Replace(hash, "v=19", "v=18", 1),
	} {
		if _, err := VerifyPassword(testPassword, encoded); !errors.Is(err, ErrInvalidPasswordHash) {
			t.Fatal("非规范编码被接受")
		}
	}
	for _, call := range []func() error{
		func() error { _, err := HashPassword("short"); return err },
		func() error { _, err := VerifyPassword("short", hash); return err },
		func() error { return VerifyPlaceholderPassword("short") },
	} {
		if !errors.Is(call(), ErrInvalidPassword) {
			t.Fatal("非法密码进入计算")
		}
	}
}
