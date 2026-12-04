package document

import (
	"errors"
	"strings"

	"agent-v2/internal/embedding"
)

// 导入与检索必须使用同一向量空间；维度相同并不代表不同模型的向量可以比较。
const (
	embeddingModel      = "bge-m3:latest"
	embeddingDigest     = "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab"
	embeddingDimensions = 1024
)

var ErrEmbeddingBatch = errors.New("document: embedding batch does not match the version identity or inputs")

func matchesEmbeddingConfig(cfg embedding.Config) bool {
	// 与客户端的配置归一化保持一致，不改变已验收的导入配置兼容行为。
	return strings.TrimSpace(cfg.Model) == embeddingModel &&
		strings.ToLower(strings.TrimSpace(cfg.Digest)) == embeddingDigest && cfg.Dimensions == embeddingDimensions
}

func validateEmbeddingBatch(batch embedding.Batch, count int) error {
	if batch.Model != embeddingModel || batch.Digest != embeddingDigest ||
		batch.Dimensions != embeddingDimensions || len(batch.Vectors) != count {
		return ErrEmbeddingBatch
	}
	// 客户端已校验元素有限且非全零；这里只核对业务所需的模型身份和一一对应关系。
	for _, vector := range batch.Vectors {
		if len(vector) != embeddingDimensions {
			return ErrEmbeddingBatch
		}
	}
	return nil
}
