package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-v2/internal/auth"
	"agent-v2/internal/store"

	"github.com/jackc/pgx/v5"
)

// 仅供本机人工复演。测试不登录、不发送业务请求，也不替操作者作决定。
func TestApprovalManualRehearsal(t *testing.T) {
	if os.Getenv("WEEK6_MANUAL") != "1" {
		t.Skip("未显式开启本机人工复演")
	}
	base := os.Getenv("DATABASE_TEST_URL")
	if validateRestartDSN(base) != nil {
		t.Fatal("请提供专用回环测试库")
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "PG") {
			t.Setenv(key, "")
		}
	}
	// 只在本次随机 schema 创建两名测试成员，不沿用自动化账号密码。
	var children []*restartProcess
	st, db, dsn := restartDatabase(t, base, &children)
	if st.Migrate(t.Context()) != nil {
		t.Fatal("初始化演示库失败")
	}
	prepareManualAccounts(t, st)
	bin := buildRestartServer(t)
	model := researchDialogue(t)
	model.prepare(t, `{"action":"propose_issue","arguments":{"title":"空表单校验","description":"合成样例中，提交空表单后未显示必填提示。","kind":"bug"}}`)
	// 等待服务已返回 202，再确认单据属于本轮申请并正常关闭旧 API。
	interrupt, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(interrupt, 10*time.Minute)
	defer cancel()
	p, proxy, events := startObservedAPI(t, &children, bin, dsn, model.url, restartKey)
	t.Logf("本机申请地址 %s，等待申请人登录并发起申请", proxy.URL)
	first := nextManualEvent(t, ctx, p, events)
	for first.httpStatus != http.StatusAccepted {
		first = nextManualEvent(t, ctx, p, events)
	}
	proxy.Close()
	p.stop(t)
	if model.count() != 1 {
		t.Fatal("草拟次数不符")
	}
	flow := originalManualFlow(t, ctx, db, first, "demo-applicant", "demo-maintainer")
	// 换签名密钥并关闭模型，按原审批与目标核对双方各自的成功响应。
	p, proxy, events = startObservedAPI(t, &children, bin, dsn, model.url, "")
	t.Logf("重启后地址 %s，请双方重新登录，核对提案、决定、查询原申请、重复决定、再次查询", proxy.URL)
	for flow.step < len(flow.requests) {
		flow.observe(nextManualEvent(t, ctx, p, events))
	}
	proxy.Close()
	p.stop(t)
	// 人工拒绝是有效决定，但不能作为批准并创建成功的演示。
	if !flow.verifyResult(t, ctx, db) {
		t.Skip("本次人工拒绝，批准演示未完成，请另起新申请")
	}
	t.Log("已观察到批准和创建，请人工确认两次查询的编号一致")
}

func originalManualFlow(t *testing.T, ctx context.Context, db *pgx.Conn, first manualEvent, applicant, reviewer string) manualFlow {
	t.Helper()
	f := manualFlow{run: first.Run, approval: first.Approval.ID, applicant: applicant, reviewer: reviewer}
	// 只认首次申请的响应，用原请求编号排除幂等重放，从持久化原单取出目标编号。
	if first.actor != applicant || first.method != "POST" || first.httpStatus != 202 ||
		first.RunStatus != "waiting_approval" || first.Approval.Status != "pending" ||
		db.QueryRow(ctx, `select a.issue_id from agent_runs r join approvals a on a.run_id=r.id and a.tenant_id=r.tenant_id
		where r.status='waiting_approval' and a.status='pending' and a.requester_user_id=$4
		and a.approver_user_id=$5 and (select count(*) from agent_runs)=1
		and r.id=$1 and a.approval_id=$2 and r.request_id=$3`, f.run, f.approval, first.RequestID, applicant, reviewer).Scan(&f.issue) != nil {
		t.Fatal("未取得唯一待审申请")
	}
	return f
}

func (f *manualFlow) verifyResult(t *testing.T, ctx context.Context, db *pgx.Conn) bool {
	t.Helper()
	var approved, rejected bool
	if f.step != len(f.requests) || db.QueryRow(ctx, `select a.status='approved' and r.status='succeeded' and exists(
		select from issues i where i.tenant_id=a.tenant_id and i.issue_id=a.issue_id and i.create_operation_id=a.operation_id),
		a.status='rejected' and r.status='canceled' and r.error_code='APPROVAL_REJECTED' and not exists(select from issues)
		from agent_runs r join approvals a on a.run_id=r.id and a.tenant_id=r.tenant_id
		where r.id=$1 and a.approval_id=$2 and a.issue_id=$3 and a.status=$4 and a.decided_by=$5`,
		f.run, f.approval, f.issue, f.decision, f.reviewer).Scan(&approved, &rejected) != nil || !approved && !rejected {
		t.Fatal("原申请、决定与落库结果不一致")
	}
	return approved
}

func prepareManualAccounts(t *testing.T, st *store.Store) {
	t.Helper()
	a, b := os.Getenv("WEEK6_APPLICANT_PASSWORD"), os.Getenv("WEEK6_REVIEWER_PASSWORD")
	if a == b || auth.ValidatePassword(a) != nil || auth.ValidatePassword(b) != nil {
		t.Fatal("需要两个不同的临时密码，长度各为 15 至 128 个字符")
	}
	t.Setenv("WEEK6_APPLICANT_PASSWORD", "")
	t.Setenv("WEEK6_REVIEWER_PASSWORD", "")
	first, err := auth.HashPassword(a)
	second, other := auth.HashPassword(b)
	ctx := t.Context()
	if err != nil || other != nil || st.BootstrapOwner(ctx, store.BootstrapOwnerParams{UserID: "demo-applicant", Username: "demo-applicant", PasswordHash: first, TenantName: "Synthetic"}) != nil ||
		st.CreateUser(ctx, store.CreateUserParams{UserID: "demo-maintainer", Username: "demo-maintainer", PasswordHash: second}) != nil ||
		st.SetMembership(ctx, "demo-applicant", "local", store.RoleDeveloper) != nil ||
		st.SetMembership(ctx, "demo-maintainer", "local", store.RoleMaintainer) != nil {
		t.Fatal("准备临时账号失败")
	}
}

func startObservedAPI(t *testing.T, children *[]*restartProcess, bin, dsn, modelURL, key string) (*restartProcess, *httptest.Server, <-chan manualEvent) {
	t.Helper()
	// 每个进程使用独立的 32 字节标准 Base64 密钥，旧凭证不能跨重启复用。
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal("生成临时认证密钥失败")
	}
	cfg := auth.JWTConfig{Secret: base64.StdEncoding.EncodeToString(secret), Issuer: "test", Audience: "test"}
	p := startRestartServer(t, children, bin, dsn, modelURL, key, restartModel, "AUTH_JWT_SECRET="+cfg.Secret)
	proxy, events := observeManualAPI(t, p.url, cfg)
	return p, proxy, events
}

// 只保留核对步骤所需的响应字段；不收集密码、Token、摘要和正文。
type manualEvent struct {
	actor, method, path string
	httpStatus          int
	RequestID           string `json:"request_id"`
	Run                 string `json:"run_id"`
	Issue               string `json:"issue_id"`
	RunStatus           string `json:"status"`
	Error               string `json:"error_code"`
	Changed             *bool  `json:"changed"`
	Approval            struct {
		ID       string `json:"approval_id"`
		Status   string `json:"status"`
		Source   string `json:"source"`
		Proposal struct {
			Issue string `json:"issue_id"`
		} `json:"proposal"`
	} `json:"approval"`
}

type manualFlow struct {
	run, approval, issue, decision string
	applicant, reviewer            string
	step                           int
	requests                       [5]string
}

func (f *manualFlow) observe(e manualEvent) {
	if f.step >= len(f.requests) || e.httpStatus != 200 || e.Approval.ID != f.approval || e.RequestID == "" {
		return
	}
	// 已消费的响应不能再次充当后续的查询或重放。
	for _, id := range f.requests[:f.step] {
		if id == e.RequestID {
			return
		}
	}
	path := "/approvals/" + f.approval
	switch f.step {
	case 0:
		// 申请人也能查单，但必须由指定审批人查看原提案才算完成此步。
		if e.actor != f.reviewer || e.method != "GET" || e.path != path || e.Approval.Source != "workflow" ||
			e.Approval.Status != "pending" || e.Approval.Proposal.Issue != f.issue {
			return
		}
	case 1, 3:
		// 第一次决定必须生效，第二次必须是同单同方向的无变更重放。
		if e.actor != f.reviewer || e.method != "POST" || e.Changed == nil || *e.Changed != (f.step == 1) ||
			!(e.path == path+"/approve" && e.Approval.Status == "approved" || e.path == path+"/reject" && e.Approval.Status == "rejected") ||
			f.step == 3 && e.Approval.Status != f.decision {
			return
		}
		f.decision = e.Approval.Status
	case 2, 4:
		// 两次都由申请人读取原 Run，成功时目标必须与申请时的数据库记录相同。
		if e.actor != f.applicant || e.method != "GET" || e.path != "/runs/"+f.run || e.Run != f.run ||
			e.Approval.Status != f.decision {
			return
		}
		if f.decision == "approved" {
			if e.RunStatus != "succeeded" || e.Issue != f.issue || e.Error != "" {
				return
			}
		} else if e.RunStatus != "canceled" || e.Error != "APPROVAL_REJECTED" || e.Issue != "" {
			return
		}
	}
	f.requests[f.step] = e.RequestID
	f.step++
}

func nextManualEvent(t *testing.T, ctx context.Context, p *restartProcess, events <-chan manualEvent) manualEvent {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatal("人工复演超时或中断，未完成")
	case <-p.done:
		t.Fatal("人工复演进程提前退出")
	case e := <-events:
		return e
	}
	return manualEvent{}
}

func observeManualAPI(t *testing.T, address string, cfg auth.JWTConfig) (*httptest.Server, <-chan manualEvent) {
	t.Helper()
	target, err := url.Parse(address)
	if err != nil || target.Scheme != "http" || target.Hostname() != "127.0.0.1" {
		t.Fatal("人工复演只允许本机 API")
	}
	tokens, err := auth.NewTokenManager(cfg)
	if err != nil {
		t.Fatal("人工复演签名配置无效")
	}
	events := make(chan manualEvent, 32)
	// 目的地址固定为夹具启动的回环 API，不使用环境代理、重定向或连接重试。
	transport := &http.Transport{DisableKeepAlives: true, DisableCompression: true}
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := r.Clone(r.Context())
		out.URL.Scheme, out.URL.Host, out.Host, out.RequestURI = target.Scheme, target.Host, target.Host, ""
		out.Header.Del("Accept-Encoding")
		resp, err := transport.RoundTrip(out)
		if err != nil {
			http.Error(w, "local API unavailable", 502)
			return
		}
		defer resp.Body.Close()
		// 完整转交有界响应后才推进步骤，不记录或解析登录响应中的凭证。
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
		if err != nil || len(body) > 1<<20 {
			http.Error(w, "invalid local response", 502)
			return
		}
		for name, values := range resp.Header {
			w.Header()[name] = values
		}
		w.WriteHeader(resp.StatusCode)
		if _, err := w.Write(body); err != nil || resp.StatusCode != 202 && (resp.StatusCode != 200 ||
			!strings.HasPrefix(r.URL.Path, "/approvals/") && !strings.HasPrefix(r.URL.Path, "/runs/")) {
			return
		}
		// 只从本轮验签成功的凭证取得身份，不能用请求参数或审批详情中的指定人代替。
		_, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		identity, err := tokens.Verify(token)
		var e manualEvent
		if err != nil || identity.TenantID != "local" || json.Unmarshal(body, &e) != nil ||
			e.RequestID == "" || e.RequestID != resp.Header.Get("X-Request-ID") {
			return
		}
		e.actor, e.method, e.path, e.httpStatus = identity.UserID, r.Method, r.URL.Path, resp.StatusCode
		select {
		case events <- e:
		default:
			t.Error("人工复演事件超限")
		}
	}))
	proxy.Config.ReadTimeout, proxy.Config.WriteTimeout = 15*time.Second, 20*time.Second
	proxy.Start()
	t.Cleanup(proxy.Close)
	return proxy, events
}
