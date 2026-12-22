-- 第七周第四阶段第四步：开放异步 Run 的 API 取消。
-- 只允许 queued -> canceled；异步绑定和 Redis 投递事实继续保持不可变。

alter table agent_runs
    drop constraint agent_runs_async_fields;

alter table agent_runs
    add constraint agent_runs_async_fields check (
        (
            num_nonnulls(
                async_contract_version,
                async_deadline_at,
                async_profile_hash,
                async_input_hash,
                async_dispatch_status,
                async_stream_id,
                async_dispatch_attempted_at,
                async_published_at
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
            and async_contract_version = 1
            and isfinite(async_deadline_at)
            and async_deadline_at > created_at
            and async_profile_hash ~ '^[0-9a-f]{64}$'
            and async_input_hash ~ '^[0-9a-f]{64}$'
            and (
                (
                    async_dispatch_status = 'pending'
                    and async_stream_id is null
                    and async_published_at is null
                    and (
                        async_dispatch_attempted_at is null
                        or (
                            isfinite(async_dispatch_attempted_at)
                            and async_dispatch_attempted_at >= created_at
                        )
                    )
                    and status in ('queued', 'canceled')
                )
                or
                (
                    async_dispatch_status = 'published'
                    and async_stream_id is not null
                    and async_stream_id ~ '^[0-9]+-[0-9]+$'
                    and async_dispatch_attempted_at is not null
                    and isfinite(async_dispatch_attempted_at)
                    and async_published_at is not null
                    and isfinite(async_published_at)
                    and async_dispatch_attempted_at >= created_at
                    and async_published_at >= async_dispatch_attempted_at
                )
                or
                (
                    async_dispatch_status = 'unknown'
                    and async_stream_id is null
                    and async_published_at is null
                    and async_dispatch_attempted_at is not null
                    and isfinite(async_dispatch_attempted_at)
                    and async_dispatch_attempted_at >= created_at
                    and status in ('queued', 'canceled')
                )
            )
        )
    );

create or replace function agent_runs_workflow_guard() returns trigger
language plpgsql
as $$
begin
    if tg_op = 'INSERT' then
        if new.async_contract_version is not null then
            if new.status <> 'queued'
                or new.async_dispatch_status <> 'pending'
                or new.async_stream_id is not null
                or new.async_dispatch_attempted_at is not null
                or new.async_published_at is not null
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

    if old.async_contract_version is not null or new.async_contract_version is not null then
        -- 异步绑定字段始终不可变；投递事实由下面的有限状态机单独控制。
        if old.async_contract_version is distinct from new.async_contract_version
            or old.async_deadline_at is distinct from new.async_deadline_at
            or old.async_profile_hash is distinct from new.async_profile_hash
            or old.async_input_hash is distinct from new.async_input_hash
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
            or old.execution_version is distinct from new.execution_version
            then
            raise exception 'async run binding is immutable' using errcode = '23514';
        end if;

        -- 投递事实未变化时允许正常的业务状态迁移；只有事实发生变化时，
        -- 才进入下面的投递状态机，避免取消 queued Run 被误判为非法写入。
        if old.async_dispatch_status = new.async_dispatch_status
            and old.async_stream_id is not distinct from new.async_stream_id
            and old.async_dispatch_attempted_at is not distinct from new.async_dispatch_attempted_at
            and old.async_published_at is not distinct from new.async_published_at then
            null;
        -- pending 只能先写入一次 attempted_at，再从 pending 进入 published/unknown；
        -- 已确认的事实不能被后续业务状态更新或恶意 SQL 改写。
        elsif old.async_dispatch_status = 'pending' then
            if new.async_dispatch_status = 'pending' then
                if old.status <> 'queued' or new.status <> 'queued'
                    or old.async_dispatch_attempted_at is not null
                    or new.async_dispatch_attempted_at is null
                    or new.async_stream_id is distinct from old.async_stream_id
                    or new.async_published_at is distinct from old.async_published_at then
                    raise exception 'invalid async dispatch fact transition' using errcode = '23514';
                end if;
            elsif new.async_dispatch_status in ('published', 'unknown') then
                if old.status <> 'queued' or new.status <> 'queued'
                    or old.async_dispatch_attempted_at is null
                    or old.async_stream_id is not null
                    or old.async_published_at is not null
                    or new.async_dispatch_attempted_at is distinct from old.async_dispatch_attempted_at then
                    raise exception 'invalid async dispatch fact transition' using errcode = '23514';
                end if;
            else
                raise exception 'invalid async dispatch fact transition' using errcode = '23514';
            end if;
        elsif old.async_dispatch_status is distinct from new.async_dispatch_status
            or old.async_stream_id is distinct from new.async_stream_id
            or old.async_dispatch_attempted_at is distinct from new.async_dispatch_attempted_at
            or old.async_published_at is distinct from new.async_published_at then
            raise exception 'async dispatch fact is immutable' using errcode = '23514';
        end if;

        -- queued 只能被 Worker 领取、过期收尾或由本人 API 取消；其余生命周期沿用原白名单。
        if old.status = new.status then
            if old.async_dispatch_status = new.async_dispatch_status
                and old.async_stream_id is not distinct from new.async_stream_id
                and old.async_dispatch_attempted_at is not distinct from new.async_dispatch_attempted_at
                and old.async_published_at is not distinct from new.async_published_at then
                raise exception 'invalid async run transition' using errcode = '23514';
            end if;
        elsif old.status = 'queued' and new.status = 'running' then
            if old.async_dispatch_status <> 'published' then
                raise exception 'async run is not published' using errcode = '23514';
            end if;
        elsif old.status = 'queued' and new.status = 'failed' then
            if old.async_dispatch_status <> 'published'
                or clock_timestamp() < old.async_deadline_at then
                raise exception 'invalid async expiration transition' using errcode = '23514';
            end if;
        elsif old.status = 'queued' and new.status = 'canceled' then
            null;
        elsif old.status = 'running' and new.status in ('succeeded', 'failed', 'canceled', 'need_input', 'waiting_approval') then
            if new.status in ('succeeded', 'need_input', 'waiting_approval')
                and clock_timestamp() >= old.async_deadline_at then
                raise exception 'async run deadline exceeded' using errcode = '23514';
            end if;
        elsif old.status = 'waiting_approval' and new.status in ('pending_verification', 'canceled') then
            null;
        elsif old.status = 'pending_verification' and new.status in ('succeeded', 'failed') then
            if new.status = 'succeeded' and clock_timestamp() >= old.async_deadline_at then
                raise exception 'async run deadline exceeded' using errcode = '23514';
            end if;
        else
            raise exception 'invalid async run transition' using errcode = '23514';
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

-- 异步 create_issue 取消后仍然没有审批行，必须让延迟配对检查接受这个终态。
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
            (r.async_contract_version is not null
                and r.status in ('queued','running','need_input','failed','canceled'))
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
