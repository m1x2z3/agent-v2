package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

var errQualityArtifact = errors.New("document quality: restricted artifact could not be saved")

// 只有此目录内保存原始答案和证据。父目录不得是符号链接或宽权限目录，
// 每次执行创建独立子目录，避免覆盖以前的基线。
func newQualityArtifact(repo string) (*os.Root, string, error) {
	parent := repo
	for _, name := range []string{".artifacts", "document-quality"} {
		parent = filepath.Join(parent, name)
		if err := os.Mkdir(parent, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, "", errQualityArtifact
		}
		info, err := os.Lstat(parent)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
			return nil, "", errQualityArtifact
		}
	}
	path, err := os.MkdirTemp(parent, "collection-")
	if err != nil {
		return nil, "", errQualityArtifact
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, "", errQualityArtifact
	}
	return root, path, nil
}

// 在同一受限目录中完成临时文件、同步和替换。失败不会截断上一次结果，
// 不将文件路径、系统错误或序列化内容带到日志。Root 限定文件操作边界。
func saveQualityResults(root *os.Root, results qualityResults) error {
	return saveQualityArtifact(root, "results.json", results)
}

func saveQualityArtifact(root *os.Root, name string, value any) error {
	if root == nil || (name != "results.json" && name != "metadata.json" && name != "reviews.json" && name != "summary.json") {
		return errQualityArtifact
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return errQualityArtifact
	}
	file, err := root.OpenFile(".results.pending", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errQualityArtifact
	}
	failed := false
	if _, err := file.Write(raw); err != nil {
		failed = true
	}
	if err := file.Sync(); err != nil {
		failed = true
	}
	if err := file.Close(); err != nil {
		failed = true
	}
	if !failed {
		if err := root.Rename(".results.pending", name); err != nil {
			failed = true
		}
	}
	if failed {
		// 即使清理临时文件也失败，仍统一报告本次写入失败，不宣称结果完整。
		if err := root.Remove(".results.pending"); err != nil {
			return errQualityArtifact
		}
		return errQualityArtifact
	}
	return nil
}
