package config

import (
	"fmt"
	"time"
)

const (
	envGitReadTimeout = "GIT_READ_TIMEOUT"

	defaultGitReadTimeout = 5 * time.Second
)

// legacyGitRepositoryKeys 是已迁入数据库的仓库存量环境键。
// 任一非空都拒绝启动，避免被静默忽略或继续形成第二套绑定来源。
var legacyGitRepositoryKeys = []string{
	"GIT_REPOSITORIES",
	"GIT_REPOSITORY_PATH",
	"GIT_REPOSITORY_TENANT_ID",
}

// gitReadTimeoutValue 只保留 Git 查询时间预算；仓库绑定已改由数据库维护。
func gitReadTimeoutValue(dotenvValues map[string]string) (time.Duration, error) {
	for _, key := range legacyGitRepositoryKeys {
		if value, ok := lookup(key, dotenvValues); ok && value != "" {
			// 不输出旧值本身，只给出固定迁移提示。
			return 0, fmt.Errorf(
				"config: %s is no longer supported; use git-repositories-admin to register repositories", key)
		}
	}
	return durationValue(envGitReadTimeout, dotenvValues, defaultGitReadTimeout)
}
