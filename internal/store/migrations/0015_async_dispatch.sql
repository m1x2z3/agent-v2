-- 第七周第二阶段：异步 Run 的 Redis 投递事实。
-- 本迁移只开放一次投递尝试的持久化和 published/unknown 事实，不接入 Publisher 或 Worker。

alter table agent_runs
    add column async_stream_id text,
    add column async_dispatch_attempted_at timestamptz,
    add column async_published_at timestamptz;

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
            and status = 'queued'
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
                )
            )
        )
    );

-- 异步 Run 仍只能保持 queued；本阶段只允许记录一次尝试和其最终投递事实。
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
        -- 先锁定异步 Run 的全部业务绑定，避免投递过程中改变执行对象或快照。
        if old.async_contract_version is distinct from new.async_contract_version
            or old.async_deadline_at is distinct from new.async_deadline_at
            or old.async_profile_hash is distinct from new.async_profile_hash
            or old.async_input_hash is distinct from new.async_input_hash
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

        -- 只有 pending 的首次尝试可以写入 attempted_at；published/unknown 只能保持原事实。
        if old.async_dispatch_status = 'pending' then
            if new.async_dispatch_status = 'pending' then
                if old.async_dispatch_attempted_at is not null
                    and new.async_dispatch_attempted_at is distinct from old.async_dispatch_attempted_at then
                    raise exception 'async dispatch attempt is immutable' using errcode = '23514';
                end if;
                if old.async_dispatch_attempted_at is not null
                    and (
                        new.async_stream_id is distinct from old.async_stream_id
                        or new.async_published_at is distinct from old.async_published_at
                    ) then
                    raise exception 'async dispatch attempt is immutable' using errcode = '23514';
                end if;
            elsif new.async_dispatch_status not in ('published', 'unknown') then
                raise exception 'invalid async dispatch transition' using errcode = '23514';
            elsif old.async_dispatch_attempted_at is null
                or new.async_dispatch_attempted_at is distinct from old.async_dispatch_attempted_at then
                raise exception 'async dispatch attempt is required and immutable' using errcode = '23514';
            end if;
        elsif new.async_dispatch_status is distinct from old.async_dispatch_status
            or new.async_stream_id is distinct from old.async_stream_id
            or new.async_dispatch_attempted_at is distinct from old.async_dispatch_attempted_at
            or new.async_published_at is distinct from old.async_published_at then
            raise exception 'async dispatch fact is immutable' using errcode = '23514';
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
