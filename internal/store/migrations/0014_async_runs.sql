-- 第七周第一阶段：异步 Run 的受理状态与执行快照。
-- 只追加迁移；本阶段只允许新异步 Run 以 queued/pending 创建，不接入 Redis 或 Worker。

alter table agent_runs
    add column async_contract_version integer,
    add column async_deadline_at timestamptz,
    add column async_profile_hash text,
    add column async_input_hash text,
    add column async_dispatch_status text;

alter table agent_runs
    drop constraint agent_runs_status_valid;
alter table agent_runs
    add constraint agent_runs_status_valid
    check (
        status in ('running', 'succeeded', 'failed', 'canceled')
        or (status = 'queued' and async_contract_version is not null)
        or (mode = 'create_issue' and status in ('need_input', 'waiting_approval', 'pending_verification'))
    );

alter table agent_runs
    drop constraint agent_runs_finished_at_matches_status;
alter table agent_runs
    add constraint agent_runs_finished_at_matches_status
    check (
        (status in ('queued', 'running', 'waiting_approval', 'pending_verification')
            and finished_at is null)
        or
        (status in ('succeeded', 'failed', 'canceled', 'need_input')
            and finished_at is not null)
    );

-- 同步 Run 不携带异步字段；本阶段异步字段只允许完整的 v1 queued 快照。
alter table agent_runs
    add constraint agent_runs_async_fields check (
        (
            num_nonnulls(
                async_contract_version,
                async_deadline_at,
                async_profile_hash,
                async_input_hash,
                async_dispatch_status
            ) = 0
            and status <> 'queued'
        )
        or
        (
            num_nonnulls(
                async_contract_version,
                async_deadline_at,
                async_profile_hash,
                async_input_hash,
                async_dispatch_status
            ) = 5
            and
            async_contract_version = 1
            and async_deadline_at is not null
            and isfinite(async_deadline_at)
            and async_deadline_at > created_at
            and async_profile_hash ~ '^[0-9a-f]{64}$'
            and async_input_hash ~ '^[0-9a-f]{64}$'
            and async_dispatch_status = 'pending'
            and status = 'queued'
        )
    );

-- queued 只是数据库受理事实，不能同时带执行结果、错误、用量或助手消息。
alter table agent_runs
    add constraint agent_runs_queued_result_empty check (
        status <> 'queued'
        or (
            assistant_message_id is null
            and analysis_summary is null
            and document_answer is null
            and error_code is null
            and error_stage is null
            and error_op is null
            and prompt_tokens is null
            and completion_tokens is null
            and total_tokens is null
        )
    );

-- workflow 字段仍由 0012 的约束负责；异步 create_issue 额外要求草拟期限与任务期限一致。
alter table agent_runs
    add constraint agent_runs_async_workflow_deadline check (
        async_contract_version is null
        or mode <> 'create_issue'
        or (
            draft_deadline_at is not null
            and async_deadline_at is not null
            and draft_deadline_at = async_deadline_at
        )
    );

-- 异步快照和状态在本阶段只允许创建，后续领取/取消/超时须由后续迁移单独开放。
create or replace function agent_runs_workflow_guard() returns trigger
language plpgsql
as $$
begin
    if tg_op = 'INSERT' then
        if new.async_contract_version is not null then
            if new.status <> 'queued'
                or new.async_dispatch_status <> 'pending'
                or new.async_deadline_at is null
                or new.async_deadline_at <= clock_timestamp() then
                raise exception 'invalid initial async state' using errcode = '23514';
            end if;
            return new;
        end if;
        if new.mode = 'create_issue' and (new.status <> 'running' or new.draft_deadline_at <= clock_timestamp()) then
            raise exception 'invalid initial workflow state' using errcode = '23514';
        end if;
        return new;
    end if;

    -- 异步字段、绑定、状态和投递事实在本阶段不可更新，避免留下未定义的领取窗口。
    if old.async_contract_version is not null or new.async_contract_version is not null then
        if old.async_contract_version is distinct from new.async_contract_version
            or old.async_deadline_at is distinct from new.async_deadline_at
            or old.async_profile_hash is distinct from new.async_profile_hash
            or old.async_input_hash is distinct from new.async_input_hash
            or old.async_dispatch_status is distinct from new.async_dispatch_status
            or old.status is distinct from new.status
            or old.mode is distinct from new.mode
            or old.tenant_id is distinct from new.tenant_id
            or old.id is distinct from new.id
            or old.conversation_id is distinct from new.conversation_id
            or old.user_message_id is distinct from new.user_message_id
            or old.request_id is distinct from new.request_id
            or old.idempotency_key is distinct from new.idempotency_key
            or old.model is distinct from new.model
            or old.created_at is distinct from new.created_at
            or old.created_by is distinct from new.created_by
            or old.approver_user_id is distinct from new.approver_user_id
            or old.draft_deadline_at is distinct from new.draft_deadline_at
            or old.execution_version is distinct from new.execution_version then
            raise exception 'async run binding is immutable' using errcode = '23514';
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

-- 0013 的最新版本：保留所有审批/核对组合，只新增无审批的异步 queued 合法组合。
create or replace function check_workflow_pair() returns trigger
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
        when a.run_id is null then
            (r.async_contract_version is not null and r.status = 'queued')
            or
            (r.async_contract_version is null
                and r.status in ('running','need_input','failed','canceled')
                and coalesce(r.error_code,'') not in ('APPROVAL_REJECTED','APPROVAL_EXPIRED',
                    'ISSUE_EXECUTION_PRECONDITION_FAILED','ISSUE_WRITE_NOT_COMMITTED'))
        when a.requester_user_id is distinct from r.created_by
            or a.approver_user_id is distinct from r.approver_user_id then false
        when a.status = 'pending' then r.status = 'waiting_approval'
        when a.status = 'rejected' then r.status = 'canceled' and r.error_code = 'APPROVAL_REJECTED'
        when a.status = 'approved' then r.status in ('pending_verification','succeeded')
            or (r.status = 'failed' and r.error_code in ('APPROVAL_EXPIRED','ISSUE_EXECUTION_PRECONDITION_FAILED'))
            or (r.status = 'failed' and r.error_code = 'ISSUE_WRITE_NOT_COMMITTED'
                and r.error_stage = 'reconciliation' and r.error_op = 'verify'
                and isfinite(r.finished_at) and r.finished_at >= a.expires_at)
        else false end
    into consistent
    from agent_runs r
    left join approvals a on a.run_id is not null
        and array[a.tenant_id,a.run_id] = array[r.tenant_id,r.id]
    where r.tenant_id = new.tenant_id and r.id = rid and r.mode = 'create_issue';
    if consistent is not true then
        raise exception 'inconsistent workflow approval' using errcode = '23514';
    end if;
    return null;
end;
$$;

-- Run 父行的 CHECK 无法阻止直接插入 tool_calls，因此对子表补同事务父状态保护。
create function tool_calls_queued_guard() returns trigger
language plpgsql
as $$
begin
    if tg_op in ('INSERT', 'UPDATE')
        and exists (
            select 1 from agent_runs
            where tenant_id = new.tenant_id and id = new.run_id and status = 'queued'
        ) then
        raise exception 'queued run cannot have tool calls' using errcode = '23514';
    end if;
    return new;
end;
$$;

create trigger tool_calls_queued_guard_trigger
before insert or update on tool_calls
for each row execute function tool_calls_queued_guard();
