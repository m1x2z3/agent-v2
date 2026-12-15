package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	// ErrIssueSeedTenantNotFound 表示目标团队不存在；种子命令不能隐式创建团队。
	ErrIssueSeedTenantNotFound = errors.New("store: issue seed tenant not found")
	// ErrIssueSeedConflict 表示同编号已有内容与种子不同；整个事务回滚，不覆盖已有行。
	ErrIssueSeedConflict = errors.New("store: issue seed content conflict")
	// ErrIssueSeedCommitUnknown 表示提交结果不确定；不能宣称成功或已回滚。
	ErrIssueSeedCommitUnknown = errors.New("store: issue seed commit outcome unknown")
)

// IssueSeedResult 只统计本次事务实际写入与跳过的数量。
type IssueSeedResult struct {
	Inserted int
	Skipped  int
}

// SeedIssues 在单事务内导入固定种子：先锁团队行串行化同团队导入，
// 再按编号核对已有内容；相同跳过且不更新时间戳，不同则整体回滚。
// 该写入只服务种子准备，不提供通用 Issue CRUD。
func (s *Store) SeedIssues(ctx context.Context, tenantID string, seeds []Issue) (result IssueSeedResult, retErr error) {
	if ctx == nil {
		return result, errors.New("store: issue seed requires a context")
	}
	if tenantID == "" || !validText(tenantID) {
		return result, invalidInput("tenant_id")
	}
	if s == nil || s.pool == nil || s.timeout <= 0 {
		return result, issueSeedError(ctx, "issue seed", errors.New("store is not ready"))
	}

	// 入参先完整校验并计算哈希，避免事务内做可提前失败的工作。
	seedIDs := make([]string, 0, len(seeds))
	hashes := make(map[string]string, len(seeds))
	for _, seed := range seeds {
		if seed.TenantID != tenantID {
			return result, invalidInput("tenant_id")
		}
		if err := ValidateIssue(seed); err != nil {
			return result, err
		}
		hash, err := IssueContentHash(seed)
		if err != nil {
			return result, err
		}
		if _, existed := hashes[seed.IssueID]; existed {
			return result, invalidInput("issues")
		}
		hashes[seed.IssueID] = hash
		seedIDs = append(seedIDs, seed.IssueID)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return result, issueSeedError(opCtx, "begin issue seed", err)
	}
	defer func() {
		// 调用方取消时仍用独立短预算释放事务和团队锁。
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if err := tx.Rollback(cleanupCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			retErr = errors.Join(retErr, issueSeedError(cleanupCtx, "rollback issue seed", err))
		}
	}()

	// 锁团队行：同团队导入串行，后进入者能看到前一个事务提交的内容。
	var locked string
	if err := tx.QueryRow(opCtx, `select id from tenants where id = $1 for update`, tenantID).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return result, ErrIssueSeedTenantNotFound
		}
		return result, issueSeedError(opCtx, "lock issue seed tenant", err)
	}

	existing, err := readIssueSeedState(opCtx, tx, tenantID, seedIDs)
	if err != nil {
		return result, err
	}

	missing := make([]Issue, 0, len(seeds))
	for _, seed := range seeds {
		currentHash, existed := existing[seed.IssueID]
		if !existed {
			missing = append(missing, seed)
			continue
		}
		// 内容哈希相同才跳过；编号相同但内容不同必须整体失败，不能覆盖。
		if currentHash != hashes[seed.IssueID] {
			// 失败时不返回部分计数，避免调用方误以为已有提交。
			return IssueSeedResult{}, ErrIssueSeedConflict
		}
		result.Skipped++
	}

	if len(missing) > 0 {
		issueIDs := make([]string, len(missing))
		titles := make([]string, len(missing))
		descriptions := make([]string, len(missing))
		kinds := make([]string, len(missing))
		statuses := make([]string, len(missing))
		assignees := make([]string, len(missing))
		for i, issue := range missing {
			issueIDs[i] = issue.IssueID
			titles[i] = issue.Title
			descriptions[i] = issue.Description
			kinds[i] = string(issue.Kind)
			statuses[i] = string(issue.Status)
			assignees[i] = issue.Assignee
		}
		// 缺少项一次批量插入；空负责人统一存 NULL，读取时再折叠为空字符串。
		if _, err := tx.Exec(opCtx, `
			insert into issues (tenant_id, issue_id, title, description, kind, status, assignee, source)
			select $1, item.issue_id, item.title, item.description, item.kind, item.status,
			       nullif(item.assignee, ''), 'seed'
			from unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[])
			     as item(issue_id, title, description, kind, status, assignee)`,
			tenantID, issueIDs, titles, descriptions, kinds, statuses, assignees,
		); err != nil {
			// 新建记录不参与哈希比对；只有本批实际撞号才由主键拒绝整批导入。
			failure := issueSeedError(opCtx, "insert issue seed", err)
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "issues_pkey" {
				return IssueSeedResult{}, errors.Join(ErrIssueSeedConflict, failure)
			}
			return IssueSeedResult{}, failure
		}
		result.Inserted = len(missing)
	}

	if err := commitIssueSeed(opCtx, tx); err != nil {
		return IssueSeedResult{}, err
	}
	return result, nil
}

// readIssueSeedState 只读取本批同号种子，不能读取新建记录的正文或计算其外发哈希。
func readIssueSeedState(ctx context.Context, tx pgx.Tx, tenantID string, seedIDs []string) (map[string]string, error) {
	rows, err := tx.Query(ctx, `
		select issue_id, title, description, kind, status, coalesce(assignee, '')
		from issues where tenant_id = $1 and source = 'seed' and issue_id = any($2::text[])`, tenantID, seedIDs)
	if err != nil {
		return nil, issueSeedError(ctx, "read issue seed", err)
	}
	defer rows.Close()

	existing := make(map[string]string)
	for rows.Next() {
		var issue Issue
		var kind, status string
		issue.TenantID = tenantID
		if err := rows.Scan(&issue.IssueID, &issue.Title, &issue.Description, &kind, &status, &issue.Assignee); err != nil {
			return nil, issueSeedError(ctx, "read issue seed", err)
		}
		issue.Kind = IssueKind(kind)
		issue.Status = IssueStatus(status)
		hash, err := IssueContentHash(issue)
		if err != nil {
			return nil, fmt.Errorf("%w: stored row", ErrInvalidIssueData)
		}
		existing[issue.IssueID] = hash
	}
	if err := rows.Err(); err != nil {
		return nil, issueSeedError(ctx, "read issue seed", err)
	}
	return existing, nil
}

func issueSeedError(ctx context.Context, op string, cause error) error {
	return &claimDBError{op: op, cause: cause, context: ctx.Err()}
}

func commitIssueSeed(ctx context.Context, tx pgx.Tx) error {
	// 尚未发送 COMMIT 的取消可以明确回滚；发送后断线或超时不能推断结果。
	if err := ctx.Err(); err != nil {
		return issueSeedError(ctx, "before issue seed commit", err)
	}
	err := tx.Commit(ctx)
	if err == nil {
		return nil
	}
	failure := issueSeedError(ctx, "commit issue seed", err)
	knownRollback := errors.Is(err, pgx.ErrTxCommitRollback)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Severity == "ERROR" &&
		pgErr.Code != "40003" && !strings.HasPrefix(pgErr.Code, "08") {
		knownRollback = true
	}
	if !knownRollback {
		return errors.Join(ErrIssueSeedCommitUnknown, failure)
	}
	return failure
}
