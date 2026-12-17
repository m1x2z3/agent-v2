-- 第六周第四阶段：持久化 Run 与 Workflow 审批关联。
-- 只追加迁移；手工审批继续使用原 18 项摘要和原键查重空间。

alter table agent_runs
    add column approver_user_id text,
    add column draft_deadline_at timestamptz,
    add column execution_version integer;

alter table agent_runs
    add constraint agent_runs_workflow_approver_fk
        foreign key (approver_user_id) references users (id),
    add constraint agent_runs_workflow_not_self
        check (approver_user_id is null or created_by is null or approver_user_id <> created_by),
    add constraint agent_runs_workflow_fields check (
        (mode <> 'create_issue'
            and approver_user_id is null and draft_deadline_at is null and execution_version is null)
        or
        (mode = 'create_issue'
            and created_by is not null and approver_user_id is not null
            and draft_deadline_at is not null and isfinite(draft_deadline_at)
            and execution_version is not null and execution_version = 1
            and id ~ '^run_[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'
            and (status = 'succeeded') = (assistant_message_id is not null)
            and (status = 'succeeded') = (analysis_summary is not null)
            and (status <> 'succeeded' or analysis_summary = '已按审批创建 Issue')
            and (num_nonnulls(prompt_tokens, completion_tokens, total_tokens) = 0
                or (status <> 'running' and num_nonnulls(prompt_tokens, completion_tokens, total_tokens) = 3
                    and prompt_tokens::numeric + completion_tokens = total_tokens)))
    );

alter table agent_runs drop constraint agent_runs_mode_check;
alter table agent_runs add constraint agent_runs_mode_check
    check (mode in ('auto', 'documents', 'create_issue'));
alter table agent_runs drop constraint agent_runs_status_valid;
alter table agent_runs add constraint agent_runs_status_valid
    check (status in ('running', 'succeeded', 'failed', 'canceled')
        or (mode = 'create_issue' and status in ('need_input', 'waiting_approval', 'pending_verification')));
alter table agent_runs drop constraint agent_runs_finished_at_matches_status;
alter table agent_runs add constraint agent_runs_finished_at_matches_status check (
    (status in ('running', 'waiting_approval', 'pending_verification') and finished_at is null)
    or
    (status in ('succeeded', 'failed', 'canceled', 'need_input') and finished_at is not null)
);

alter table approvals
    add column run_id text;
alter table approvals alter column idempotency_key drop not null;
-- 手工单键必填；Workflow 单键必须为 SQL NULL，不能用空串或占位键混用。
alter table approvals add constraint approvals_source check (
    (run_id is null and idempotency_key is not null and btrim(idempotency_key) <> '')
    or
    (run_id is not null and btrim(run_id) <> '' and idempotency_key is null)
);
alter table approvals add constraint approvals_run_fk
    foreign key (tenant_id, run_id) references agent_runs (tenant_id, id);

-- 手工键只在手工单空间内互斥；不能拿 array 中两个 NULL 相等来阻止第二张 Workflow 单。
alter table approvals drop constraint approvals_request_key_uq;
alter table approvals add constraint approvals_request_key_uq
    exclude using hash ((array[tenant_id, requester_user_id, idempotency_key]) with =)
    where (run_id is null);
alter table approvals add constraint approvals_run_uq
    exclude using hash ((array[tenant_id, run_id]) with =)
    where (run_id is not null);

-- 扩展不可变保护：来源和 Run 关联也不能改签、转挂或清空。
create or replace function approvals_guard() returns trigger
language plpgsql
as $$
declare
    run_mode text;
    run_status text;
    run_creator text;
    run_approver text;
    run_version integer;
    run_created timestamptz;
    run_deadline timestamptz;
    locked_at timestamptz;
begin
    if tg_op = 'DELETE' then
        raise exception 'approval rows are immutable' using errcode = '23514';
    end if;
    if tg_op = 'INSERT' then
        if new.status <> 'pending' or new.decided_at is not null or new.decided_by is not null then
            raise exception 'approval must start pending' using errcode = '23514';
        end if;
        if new.run_id is not null then
            select mode, status, created_by, approver_user_id, execution_version, created_at, draft_deadline_at
            into run_mode, run_status, run_creator, run_approver, run_version, run_created, run_deadline
            from agent_runs
            where tenant_id = new.tenant_id and id = new.run_id for update;
            -- 既要保证挂单时仍有预算，也不能写入早于申请或晚于当前时刻的提案。
            locked_at := clock_timestamp();
            if not found
                or run_mode <> 'create_issue' or run_status <> 'running'
                or run_creator is distinct from new.requester_user_id
                or run_approver is distinct from new.approver_user_id
                or run_version is distinct from 1 or run_deadline is null
                or new.created_at < run_created or new.created_at >= run_deadline
                or new.created_at > locked_at or locked_at >= run_deadline then
                raise exception 'workflow approval source is invalid' using errcode = '23514';
            end if;
        end if;
        return new;
    end if;
    if old.status <> 'pending' then
        raise exception 'approval is already decided' using errcode = '23514';
    end if;
    if new.status not in ('approved', 'rejected') or new.decided_at is null or new.decided_by is null then
        raise exception 'approval decision is incomplete' using errcode = '23514';
    end if;
    if new.approval_id is distinct from old.approval_id
        or new.tenant_id is distinct from old.tenant_id
        or new.requester_user_id is distinct from old.requester_user_id
        or new.approver_user_id is distinct from old.approver_user_id
        or new.idempotency_key is distinct from old.idempotency_key
        or new.run_id is distinct from old.run_id
        or new.operation_id is distinct from old.operation_id
        or new.tool_name is distinct from old.tool_name
        or new.tool_version is distinct from old.tool_version
        or new.target_kind is distinct from old.target_kind
        or new.require_absent is distinct from old.require_absent
        or new.issue_id is distinct from old.issue_id
        or new.title is distinct from old.title
        or new.description is distinct from old.description
        or new.kind is distinct from old.kind
        or new.initial_status is distinct from old.initial_status
        or new.assignee is distinct from old.assignee
        or new.binding_hash is distinct from old.binding_hash
        or new.created_at is distinct from old.created_at
        or new.expires_at is distinct from old.expires_at then
        raise exception 'approval binding is immutable' using errcode = '23514';
    end if;
    if new.decided_by <> old.approver_user_id then
        raise exception 'only the designated approver may decide' using errcode = '23514';
    end if;
    return new;
end;
$$;

-- Workflow Run 的申请归属和执行版本不可在后续更新中改签或转挂。
create function agent_runs_workflow_guard() returns trigger
language plpgsql
as $$
begin
    if tg_op = 'INSERT' then
        if new.mode = 'create_issue' and (new.status <> 'running' or new.draft_deadline_at <= clock_timestamp()) then
            raise exception 'invalid initial workflow state' using errcode = '23514';
        end if;
        return new;
    end if;
    if old.mode <> 'create_issue' and new.mode <> 'create_issue' then
        return new;
    end if;
    if new.mode is distinct from old.mode
        or new.tenant_id is distinct from old.tenant_id
        or new.id is distinct from old.id
        or new.conversation_id is distinct from old.conversation_id
        or new.user_message_id is distinct from old.user_message_id
        or new.request_id is distinct from old.request_id
        or new.idempotency_key is distinct from old.idempotency_key
        or new.model is distinct from old.model
        or new.created_at is distinct from old.created_at
        or new.created_by is distinct from old.created_by
        or new.approver_user_id is distinct from old.approver_user_id
        or new.draft_deadline_at is distinct from old.draft_deadline_at
        or new.execution_version is distinct from old.execution_version
        or (old.status <> 'running' and
            row(new.prompt_tokens,new.completion_tokens,new.total_tokens) is distinct from
            row(old.prompt_tokens,old.completion_tokens,old.total_tokens)) then
        raise exception 'workflow run binding is immutable' using errcode = '23514';
    end if;
    if not (
        (old.status = 'running' and new.status in ('need_input','failed','canceled','waiting_approval')
            and clock_timestamp() < old.draft_deadline_at)
        or (old.status = 'waiting_approval' and new.status in ('pending_verification','canceled'))
        or (old.status = 'pending_verification' and new.status in ('succeeded','failed'))
    ) then
        raise exception 'invalid workflow transition' using errcode = '23514';
    end if;
    return new;
end;
$$;

create trigger agent_runs_workflow_guard_trigger
before insert or update on agent_runs
for each row execute function agent_runs_workflow_guard();

-- 两张表在同一事务内分步写入。提交前按原键重读最终组合，不使用触发时的旧状态。
create function check_workflow_pair() returns trigger
language plpgsql
as $$
declare
    rid text;
    consistent boolean;
begin
    if tg_table_name = 'agent_runs' then
        rid := new.id;
    else
        rid := new.run_id;
    end if;
    select case
        when a.run_id is null then r.status in ('running','need_input','failed','canceled')
            and coalesce(r.error_code,'') not in ('APPROVAL_REJECTED','APPROVAL_EXPIRED','ISSUE_EXECUTION_PRECONDITION_FAILED')
        when a.requester_user_id is distinct from r.created_by
            or a.approver_user_id is distinct from r.approver_user_id then false
        when a.status = 'pending' then r.status = 'waiting_approval'
        when a.status = 'rejected' then r.status = 'canceled' and r.error_code = 'APPROVAL_REJECTED'
        when a.status = 'approved' then r.status in ('pending_verification','succeeded')
            or (r.status = 'failed' and r.error_code in ('APPROVAL_EXPIRED','ISSUE_EXECUTION_PRECONDITION_FAILED'))
        else false end
    into consistent
    from agent_runs r
    left join approvals a on a.run_id is not null and array[a.tenant_id,a.run_id] = array[r.tenant_id,r.id]
    where r.tenant_id = new.tenant_id and r.id = rid and r.mode = 'create_issue';
    if consistent is not true then
        raise exception 'inconsistent workflow approval' using errcode = '23514';
    end if;
    return null;
end;
$$;

create constraint trigger workflow_run_pair
after insert or update on agent_runs deferrable initially deferred
for each row when (new.mode = 'create_issue') execute function check_workflow_pair();

create constraint trigger workflow_approval_pair
after insert or update on approvals deferrable initially deferred
for each row when (new.run_id is not null) execute function check_workflow_pair();
