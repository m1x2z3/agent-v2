package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 发布基线只包含白名单统计字段。此测试检查已确认快照的一致性，
// 不重新评审语义、不调用外部服务，也不把旧基线当作当前模型重新验收。
func TestDocumentQualityPublishedBaseline(t *testing.T) {
	data := qualityDatasetFixture(t)
	raw, err := os.ReadFile(filepath.Join(qualityFixtureDirectory, "baseline-summary.json"))
	var summary qualitySummary
	if err != nil || decodeQualityJSON(raw, &summary) != nil {
		t.Fatal("published quality baseline is invalid")
	}
	if summary.ResultsSHA != "c8c56b6c1847f4e1e6a2d5e88bbfd75c694a09356fb0c670bba8629a17fe3707" ||
		summary.Origin != "real" || summary.Status != "passed" || summary.Blockers != 0 ||
		len(summary.Cases) != 90 {
		t.Fatal("published quality baseline identity differs")
	}
	qualityAssertRatio(t, summary.Total.Recall5, 60, 60)
	qualityAssertRatio(t, summary.Total.Citations, 160, 172)
	qualityAssertRatio(t, summary.Total.Refusals, 30, 30)
	qualityAssertRatio(t, summary.Total.CompleteAnswer, 50, 60)
	qualityAssertRatio(t, summary.Total.FalseRefusals, 2, 60)
	qualityAssertRatio(t, summary.Total.Completion, 90, 90)
	// 从公开逐题分数重新汇总，防止只更新总分却漏更新某题或某轮。
	var rounds [3]qualityMetrics
	for i, row := range summary.Cases {
		if row.Round != i/30+1 || row.CaseID != fmt.Sprintf("q%02d", i%30+1) ||
			row.Citations.Numerator < 0 || row.Citations.Numerator > float64(row.Citations.Denominator) {
			t.Fatal("published quality case identity or score differs")
		}
		m := &rounds[row.Round-1]
		m.Citations.Numerator += row.Citations.Numerator
		m.Citations.Denominator += row.Citations.Denominator
		if len(data.Cases[i%30].RequiredFacts) > 0 {
			if row.CorrectRefusal {
				t.Fatal("answerable case cannot be a correct refusal")
			}
			if row.CompleteAnswer {
				m.CompleteAnswer.Numerator++
			}
		} else {
			if row.CompleteAnswer {
				t.Fatal("unanswerable case cannot be a complete answer")
			}
			if row.CorrectRefusal {
				m.Refusals.Numerator++
			}
		}
	}
	for i, m := range rounds {
		qualityAssertRatio(t, summary.Rounds[i].Citations, m.Citations.Numerator, m.Citations.Denominator)
		qualityAssertRatio(t, summary.Rounds[i].CompleteAnswer, m.CompleteAnswer.Numerator, 20)
		qualityAssertRatio(t, summary.Rounds[i].Refusals, m.Refusals.Numerator, 10)
	}
}

// 独立离线计分，不加载配置、不调用模型。输入是逐条语义复核的 reviews.json，
// 只允许选择当前仓库受限目录中的一份采集结果，不自动生成语义判断。
func TestDocumentQualityReviewArtifacts(t *testing.T) {
	name := os.Getenv("DOCUMENT_QUALITY_REVIEW")
	if name == "" {
		t.Skip("DOCUMENT_QUALITY_REVIEW is not set; artifact scoring not run")
	}
	if filepath.Base(name) != name || !strings.HasPrefix(name, "collection-") {
		t.Fatal("invalid quality artifact selection")
	}
	path := filepath.Join("../..", ".artifacts/document-quality", name)
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatal("quality review directory is not private")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal("open quality review directory failed")
	}
	defer func() {
		if root.Close() != nil {
			t.Error("close quality review directory failed")
		}
	}()
	data := qualityDatasetFixture(t)
	read := func(name string) []byte {
		t.Helper()
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 1<<20 {
			t.Fatal("quality review input is unavailable or not private")
		}
		raw, err := root.ReadFile(name)
		if err != nil {
			t.Fatal("read quality review input failed")
		}
		return raw
	}
	raw := read("results.json")
	var reviews qualityReviews
	if decodeQualityJSON(read("reviews.json"), &reviews) != nil {
		t.Fatal("quality review JSON is invalid")
	}
	summary, err := scoreDocumentQuality(data, raw, reviews)
	if err != nil {
		t.Fatal(err)
	}
	if saveQualityArtifact(root, "summary.json", summary) != nil {
		t.Fatal("save quality review summary failed")
	}
	t.Logf("status=%s recall=%.4f citations=%.4f refusals=%.4f complete_answer=%.4f false_refusal=%.4f",
		summary.Status, summary.Total.Recall5.value(), summary.Total.Citations.value(),
		summary.Total.Refusals.value(), summary.Total.CompleteAnswer.value(), summary.Total.FalseRefusals.value())
}
