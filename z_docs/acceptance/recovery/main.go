// Command recovery 验证第七周恢复服务的确定性契约和命令入口边界。
//
// 真实 PostgreSQL/Redis 依赖由 week7-preflight.sh 条件提供；依赖缺失时，
// 本入口只执行不访问外部资源的组件级检查，不把组件级结果描述成端到端通过。
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "week7-recovery:", err)
		os.Exit(1)
	}
	fmt.Println("week7 recovery component acceptance passed")
}

func run(ctx context.Context) error {
	goBin := os.Getenv("GO_BIN")
	if strings.TrimSpace(goBin) == "" {
		goBin = "/Users/mengxiangzhi/sdk/go1.25.1/bin/go"
	}
	// 运行恢复服务已有确定性测试，覆盖正向证据、缺失证据、Pending 分类、
	// 终态 ACK、未确认 ACK 和未尝试投递拒绝等关键失败路径。
	tests := exec.CommandContext(ctx, goBin, "test", "-mod=readonly", "./internal/recovery", "-count=1")
	tests.Dir = repositoryRoot()
	if output, err := tests.CombinedOutput(); err != nil {
		_ = output
		return errors.New("recovery service tests failed")
	}
	if binary := strings.TrimSpace(os.Getenv("RECOVERY_BIN")); binary != "" {
		if err := checkCommandBoundary(ctx, binary); err != nil {
			return err
		}
	}
	return nil
}

func checkCommandBoundary(ctx context.Context, binary string) error {
	// 缺少目标参数时必须安全失败，不输出标准 JSON，也不能泄露配置名称。
	command := exec.CommandContext(ctx, binary, "reconcile")
	command.Env = []string{"PATH=" + os.Getenv("PATH")}
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err == nil {
		return errors.New("async-recovery accepted an incomplete target")
	}
	if stdout.Len() != 0 {
		return errors.New("async-recovery wrote output for a failed command")
	}
	if bytes.Contains(stderr.Bytes(), []byte("DATABASE_URL")) ||
		bytes.Contains(stderr.Bytes(), []byte("REDIS_PASSWORD")) {
		return errors.New("async-recovery leaked configuration details")
	}
	return nil
}

func repositoryRoot() string {
	if root := strings.TrimSpace(os.Getenv("ACCEPTANCE_ROOT")); root != "" {
		return root
	}
	root, err := os.Getwd()
	if err != nil {
		return "."
	}
	return root
}
