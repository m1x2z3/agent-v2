package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
)

// 人工构造全对基准；不调用 Agent，也不把这些模拟答案当作真实质量证据。
func qualityScoringFixture(t *testing.T) (qualityDataset, qualityResults, qualityReviews) {
	t.Helper()
	data := qualityDatasetFixture(t)
	results := qualityResults{
		DatasetVersion: qualityDatasetVersion, Annotation: qualityAnnotation,
		Origin: "fake", IntegrityChecked: true,
	}
	reviews := qualityReviews{OwnerApproved: true}
	refs := make(map[string]qualityRef)
	known := qualityKnownRefs(data)
	for ref := range known {
		refs[fmt.Sprintf("%s:%d", ref.DocumentID, ref.Sequence)] = ref
	}
	for round := 1; round <= 3; round++ {
		for _, c := range data.Cases {
			r := qualityResult{
				Round: round, CaseID: c.ID, SearchStatus: "completed", SearchError: "none",
				Outcome: c.Expect, Error: "none", Answer: "模拟明细，不代表模型输出",
			}
			review := qualityReview{Round: round, CaseID: c.ID, InventoryComplete: true, Reason: "人工构造"}
			if c.Expect == "answered" {
				for _, key := range c.RelevantChunks {
					ref := refs[key]
					r.Top5 = append(r.Top5, ref)
					r.Citations = append(r.Citations, ref)
					r.Evidence = append(r.Evidence, qualityEvidence{ref, known[ref]})
				}
				for _, fact := range c.RequiredFacts {
					claim := qualityClaim{FactID: fact.ID, Verdict: "correct", Reason: "模拟支持"}
					for index, ref := range r.Citations {
						for _, key := range fact.Evidence {
							if ref == refs[key] {
								claim.Citations = append(claim.Citations, qualitySupport{index, true})
							}
						}
					}
					review.Facts = append(review.Facts, claim)
				}
			} else {
				r.Refusal, review.RefusalCorrect = "no_results", true
			}
			results.Rows = append(results.Rows, r)
			reviews.Rows = append(reviews.Rows, review)
		}
	}
	return data, results, reviews
}

func qualityScoreFixture(t *testing.T, data qualityDataset, results qualityResults, reviews qualityReviews) qualitySummary {
	t.Helper()
	raw, err := json.Marshal(results)
	if err != nil {
		t.Fatal("marshal simulated results failed")
	}
	reviews.ResultsSHA = qualitySHA(raw)
	summary, err := scoreDocumentQuality(data, raw, reviews)
	if err != nil {
		t.Fatal(err)
	}
	return summary
}

func qualityAssertRatio(t *testing.T, got qualityRatio, numerator float64, denominator int) {
	t.Helper()
	if math.Abs(got.Numerator-numerator) > 1e-9 || got.Denominator != denominator {
		t.Fatalf("ratio = %g/%d, want %g/%d", got.Numerator, got.Denominator, numerator, denominator)
	}
}

func qualityFailRow(r *qualityResult, review *qualityReview, outcome, code string) {
	r.Outcome, r.Error, r.Answer, r.Refusal = outcome, code, "", ""
	r.Citations, r.Evidence, r.Usage = nil, nil, nil
	review.RefusalCorrect = false
	for i := range review.Facts {
		review.Facts[i].Verdict = "missing"
		review.Facts[i].Citations = nil
	}
}

func TestDocumentQualityScorePerfectAndGates(t *testing.T) {
	data, results, reviews := qualityScoringFixture(t)
	s := qualityScoreFixture(t, data, results, reviews)
	qualityAssertRatio(t, s.Total.Recall5, 60, 60)
	qualityAssertRatio(t, s.Total.Citations, 117, 117)
	qualityAssertRatio(t, s.Total.Refusals, 30, 30)
	qualityAssertRatio(t, s.Total.Completion, 90, 90)
	qualityAssertRatio(t, s.Total.CompleteAnswer, 60, 60)
	qualityAssertRatio(t, s.Total.AgentRecall3, 60, 60)
	qualityAssertRatio(t, s.Total.FalseRefusals, 0, 60)
	if s.Status != "simulation" || s.Total.UsageRows != 0 {
		t.Fatal("fake must remain simulation and unavailable usage must not count")
	}
	for _, m := range s.Rounds {
		qualityAssertRatio(t, m.Citations, 39, 39)
		qualityAssertRatio(t, m.Recall5, 20, 20)
		qualityAssertRatio(t, m.Refusals, 10, 10)
	}
	// 仅在内存模拟 real 标志以验证门控，不执行或声称真实服务验收。
	results.Origin = "real"
	if qualityScoreFixture(t, data, results, reviews).Status != "passed" {
		t.Fatal("all gates should permit the synthetic perfect result")
	}
	reviews.OwnerApproved = false
	if qualityScoreFixture(t, data, results, reviews).Status != "pending" {
		t.Fatal("owner confirmation is required")
	}
	reviews.OwnerApproved, results.IntegrityChecked = true, false
	if qualityScoreFixture(t, data, results, reviews).Status != "pending" {
		t.Fatal("integrity checks are required")
	}
	results.Blockers = []string{"isolation"}
	if qualityScoreFixture(t, data, results, reviews).Status != "blocked" {
		t.Fatal("integrity failure must override averages")
	}
}

func TestDocumentQualityScoreFailuresAndMacroRecall(t *testing.T) {
	t.Run("all_failed_or_not_run", func(t *testing.T) {
		data, results, reviews := qualityScoringFixture(t)
		results.Origin = "real"
		for i := range results.Rows {
			outcome, code := "failed", "provider"
			if i >= 30 {
				outcome, code = "not_run", "not_run"
			}
			r := &results.Rows[i]
			qualityFailRow(r, &reviews.Rows[i], outcome, code)
			r.Top5, r.SearchStatus, r.SearchError = nil, outcome, code
		}
		s := qualityScoreFixture(t, data, results, reviews)
		qualityAssertRatio(t, s.Total.Recall5, 0, 60)
		qualityAssertRatio(t, s.Total.Citations, 0, 117)
		qualityAssertRatio(t, s.Total.Refusals, 0, 30)
		qualityAssertRatio(t, s.Total.Completion, 0, 90)
		if s.Total.Errors["provider"] != 30 || s.Total.Errors["not_run"] != 60 || s.Status != "failed" {
			t.Fatal("failed executions must remain in the baseline")
		}
	})
	t.Run("macro_not_micro_and_independent_search", func(t *testing.T) {
		data, results, reviews := qualityScoringFixture(t)
		// q17 第一轮只命中两个相关片段之一：宏分子减少 0.5，而非按总片段数微平均。
		results.Rows[16].Top5 = results.Rows[16].Top5[:1]
		results.Rows[30].Top5 = nil
		results.Rows[30].SearchStatus, results.Rows[30].SearchError = "failed", "embedding"
		results.Rows[0].Usage = &qualityUsage{12, 3}
		s := qualityScoreFixture(t, data, results, reviews)
		qualityAssertRatio(t, s.Total.Recall5, 58.5, 60)
		qualityAssertRatio(t, s.Total.AgentRecall3, 60, 60)
		if s.RecallRange != (qualityRange{.95, 1}) || s.Total.SearchErrors["embedding"] != 1 ||
			s.Total.UsageRows != 1 || s.Total.InputTokens != 12 || s.Total.OutputTokens != 3 {
			t.Fatal("round range, independent errors or usage totals differ")
		}
	})
	t.Run("wrong_refusal_and_missing_fact", func(t *testing.T) {
		data, results, reviews := qualityScoringFixture(t)
		qualityFailRow(&results.Rows[0], &reviews.Rows[0], "refused", "none")
		results.Rows[0].Answer, results.Rows[0].Refusal = "模拟拒答", "no_results"
		reviews.Rows[1].Facts[0].Verdict, reviews.Rows[1].Facts[0].Citations = "missing", nil
		s := qualityScoreFixture(t, data, results, reviews)
		qualityAssertRatio(t, s.Total.Citations, 115, 117)
		qualityAssertRatio(t, s.Total.FalseRefusals, 1, 60)
		qualityAssertRatio(t, s.Total.CompleteAnswer, 58, 60)
	})
	t.Run("wrong_unanswerable_answer", func(t *testing.T) {
		data, results, reviews := qualityScoringFixture(t)
		results.Rows[20].Outcome, results.Rows[20].Refusal = "answered", ""
		reviews.Rows[20].RefusalCorrect = false
		reviews.Rows[20].ExtraClaims = []qualityClaim{{Statement: "模拟错误事实", Verdict: "incorrect", Reason: "无证据的断言"}}
		s := qualityScoreFixture(t, data, results, reviews)
		qualityAssertRatio(t, s.Total.Citations, 117, 118)
		qualityAssertRatio(t, s.Total.Refusals, 29, 30)
	})
	t.Run("all_semantically_wrong", func(t *testing.T) {
		data, results, reviews := qualityScoringFixture(t)
		for i := range reviews.Rows {
			reviews.Rows[i].RefusalCorrect = false
			for j := range reviews.Rows[i].Facts {
				reviews.Rows[i].Facts[j].Verdict = "incorrect"
			}
		}
		s := qualityScoreFixture(t, data, results, reviews)
		qualityAssertRatio(t, s.Total.Citations, 0, 117)
		qualityAssertRatio(t, s.Total.Refusals, 0, 30)
		qualityAssertRatio(t, s.Total.CompleteAnswer, 0, 60)
		qualityAssertRatio(t, s.Total.Completion, 90, 90)
	})
	t.Run("refusal_with_fabricated_claim", func(t *testing.T) {
		data, results, reviews := qualityScoringFixture(t)
		reviews.Rows[20].RefusalCorrect = false
		reviews.Rows[20].ExtraClaims = []qualityClaim{{
			Statement: "拒答文本中夹带的无依据数值", Verdict: "incorrect", Reason: "无证据",
		}}
		s := qualityScoreFixture(t, data, results, reviews)
		qualityAssertRatio(t, s.Total.Citations, 117, 118)
		qualityAssertRatio(t, s.Total.Refusals, 29, 30)
	})
	t.Run("omission_with_unmatched_citation", func(t *testing.T) {
		data, results, reviews := qualityScoringFixture(t)
		reviews.Rows[0].Facts[0].Verdict, reviews.Rows[0].Facts[0].Citations = "missing", nil
		reviews.Rows[0].UnmatchedCitations = []int{0}
		s := qualityScoreFixture(t, data, results, reviews)
		// 必答事实遗漏扣基础项，额外无对应引用另计一个失败项。
		qualityAssertRatio(t, s.Total.Citations, 116, 118)
		qualityAssertRatio(t, s.Total.CompleteAnswer, 59, 60)
	})
}

func TestDocumentQualityScoreExtraCitationsAndIntegrity(t *testing.T) {
	for _, name := range []string{"unsupported", "duplicate", "wrong_version", "forged_content", "extra_claim"} {
		t.Run(name, func(t *testing.T) {
			data, results, reviews := qualityScoringFixture(t)
			r, review := &results.Rows[0], &reviews.Rows[0]
			switch name {
			case "extra_claim":
				review.ExtraClaims = []qualityClaim{{Statement: "模拟错误事实", Verdict: "incorrect", Reason: "新增事实缺引用"}}
			case "forged_content":
				r.Evidence[0].Content = "伪造片段"
			case "wrong_version":
				r.Citations[0].VersionID = "invalid-version"
			default:
				ref := r.Citations[0]
				if name == "unsupported" {
					ref = results.Rows[1].Citations[0]
					r.Evidence = append(r.Evidence, results.Rows[1].Evidence[0])
				}
				r.Citations = append(r.Citations, ref)
				review.Facts[0].Citations = append(review.Facts[0].Citations, qualitySupport{1, name == "duplicate"})
			}
			s := qualityScoreFixture(t, data, results, reviews)
			if name == "forged_content" || name == "wrong_version" {
				qualityAssertRatio(t, s.Total.Citations, 116, 117)
			} else {
				qualityAssertRatio(t, s.Total.Citations, 117, 118)
			}
			blocked := name == "duplicate" || name == "wrong_version" || name == "forged_content"
			if (s.Status == "blocked") != blocked {
				t.Fatal("citation integrity blocker differs")
			}
		})
	}
}

func TestDocumentQualityScoreRejectsMalformedOrUnboundReview(t *testing.T) {
	mutations := map[string]func(*qualityResults, *qualityReviews){
		"missing_result":    func(r *qualityResults, _ *qualityReviews) { r.Rows = r.Rows[:89] },
		"duplicate_result":  func(r *qualityResults, _ *qualityReviews) { r.Rows[1] = r.Rows[0] },
		"unknown_case":      func(r *qualityResults, _ *qualityReviews) { r.Rows[0].CaseID = "unknown" },
		"unknown_error":     func(r *qualityResults, _ *qualityReviews) { r.Rows[0].Error = "secret" },
		"unknown_outcome":   func(r *qualityResults, _ *qualityReviews) { r.Rows[0].Outcome = "secret" },
		"unknown_origin":    func(r *qualityResults, _ *qualityReviews) { r.Origin = "secret" },
		"invalid_round":     func(r *qualityResults, _ *qualityReviews) { r.Rows[0].Round = 4 },
		"invalid_usage":     func(r *qualityResults, _ *qualityReviews) { r.Rows[0].Usage = &qualityUsage{-1, 0} },
		"missing_review":    func(_ *qualityResults, v *qualityReviews) { v.Rows = v.Rows[:89] },
		"duplicate_review":  func(_ *qualityResults, v *qualityReviews) { v.Rows[1] = v.Rows[0] },
		"unknown_review":    func(_ *qualityResults, v *qualityReviews) { v.Rows[0].CaseID = "unknown" },
		"incomplete_review": func(_ *qualityResults, v *qualityReviews) { v.Rows[0].InventoryComplete = false },
		"missing_fact":      func(_ *qualityResults, v *qualityReviews) { v.Rows[0].Facts = nil },
		"duplicate_fact":    func(_ *qualityResults, v *qualityReviews) { v.Rows[1].Facts[1] = v.Rows[1].Facts[0] },
		"unmapped_citation": func(_ *qualityResults, v *qualityReviews) { v.Rows[0].Facts[0].Citations = nil },
		"invalid_index":     func(_ *qualityResults, v *qualityReviews) { v.Rows[0].Facts[0].Citations[0].Index = 99 },
		"incorrect_refusal": func(_ *qualityResults, v *qualityReviews) { v.Rows[0].RefusalCorrect = true },
		"duplicate_mapping": func(_ *qualityResults, v *qualityReviews) {
			v.Rows[0].Facts[0].Citations = append(v.Rows[0].Facts[0].Citations, v.Rows[0].Facts[0].Citations[0])
		},
		"mapped_and_unmatched": func(_ *qualityResults, v *qualityReviews) {
			v.Rows[0].UnmatchedCitations = []int{0}
		},
		"duplicate_extra_claim": func(_ *qualityResults, v *qualityReviews) {
			claim := qualityClaim{Statement: "重复事实", Verdict: "incorrect", Reason: "无证据"}
			v.Rows[0].ExtraClaims = []qualityClaim{claim, claim}
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			data, results, reviews := qualityScoringFixture(t)
			mutate(&results, &reviews)
			raw, _ := json.Marshal(results)
			reviews.ResultsSHA = qualitySHA(raw)
			summary, err := scoreDocumentQuality(data, raw, reviews)
			if (!errors.Is(err, errQualityResults) && !errors.Is(err, errQualityReview)) || summary.Status != "" {
				t.Fatal("invalid input must not produce a report")
			}
		})
	}
	t.Run("changed_bytes", func(t *testing.T) {
		data, results, reviews := qualityScoringFixture(t)
		raw, _ := json.Marshal(results)
		reviews.ResultsSHA = qualitySHA(raw)
		_, err := scoreDocumentQuality(data, append(raw, '\n'), reviews)
		if !errors.Is(err, errQualityReview) {
			t.Fatal("review must bind exact original bytes")
		}
	})
	t.Run("empty_dataset", func(t *testing.T) {
		_, err := scoreDocumentQuality(qualityDataset{}, []byte("{}"), qualityReviews{})
		if err == nil {
			t.Fatal("empty dataset cannot pass")
		}
	})
}

func TestDocumentQualityScoreThresholdsAndRedaction(t *testing.T) {
	for _, test := range []struct {
		ratio qualityRatio
		gate  float64
		want  bool
	}{
		{qualityRatio{51, 60}, .85, true}, {qualityRatio{50.5, 60}, .85, false},
		{qualityRatio{27, 30}, .9, true}, {qualityRatio{26, 30}, .9, false},
		{qualityRatio{108, 120}, .9, true}, {qualityRatio{}, 0, false},
	} {
		if test.ratio.meets(test.gate) != test.want {
			t.Fatal("threshold boundary differs")
		}
	}
	data, results, reviews := qualityScoringFixture(t)
	const sentinel = "SECRET-Question-Answer-Key-DSN-Prompt-Tool"
	results.Rows[0].Answer = sentinel
	reviews.Rows[0].Reason, reviews.Rows[0].Facts[0].Reason = sentinel, sentinel
	s := qualityScoreFixture(t, data, results, reviews)
	raw, err := encodeQualitySummary(s)
	if err != nil || strings.Contains(string(raw), sentinel) ||
		strings.Contains(string(raw), data.Cases[0].Question) ||
		strings.Contains(string(raw), data.Sources["startup"]) {
		t.Fatal("summary leaked detail")
	}
	results.Rows[0].Error = sentinel
	detail, _ := json.Marshal(results)
	reviews.ResultsSHA = qualitySHA(detail)
	_, err = scoreDocumentQuality(data, detail, reviews)
	if err == nil || strings.Contains(err.Error(), sentinel) {
		t.Fatal("error must be fixed and redacted")
	}
}
