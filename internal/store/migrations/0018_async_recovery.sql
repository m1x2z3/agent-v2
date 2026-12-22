-- 第七周第五阶段第一步：异步恢复记录与单向发布事实确认。
-- 本迁移不改变 Run 业务状态机，只增加可审计记录，并允许 unknown -> published。

create table async_recovery_cases (
    case_id           text        primary key,
    dedupe_key        text        not null unique,
    tenant_id         text        null,
    run_id            text        null,
    stream_id         text        null,
    kind              text        not null,
    state             text        not null,
    dispatch_status   text        null,
    pending_idle_ms   bigint      null,
    delivery_count    integer     null,
    observed_at       timestamptz not null default clock_timestamp(),
    resolved_at       timestamptz null,
    constraint async_recovery_case_id_not_blank check (btrim(case_id) <> ''),
    constraint async_recovery_dedupe_key_valid check (dedupe_key ~ '^[0-9a-f]{64}$'),
    constraint async_recovery_tenant_run_pair check (
        (tenant_id is null and run_id is null)
        or (tenant_id is not null and run_id is not null
            and btrim(tenant_id) <> '' and btrim(run_id) <> '')
    ),
    constraint async_recovery_stream_id_valid check (
        stream_id is null or stream_id ~ '^[0-9]+-[0-9]+$'
    ),
    constraint async_recovery_kind_valid check (
        kind in (
            'publish_unconfirmed',
            'publication_confirmed',
            'publication_conflict',
            'published_stream_missing',
            'worker_in_progress_unconfirmed',
            'worker_running_without_pending',
            'terminal_pending',
            'invalid_stream_entry',
            'stream_binding_conflict',
            'orphan_stream_entry'
        )
    ),
    constraint async_recovery_state_valid check (
        state in ('open', 'awaiting_review', 'resolved')
    ),
    constraint async_recovery_dispatch_status_valid check (
        dispatch_status is null
        or dispatch_status in ('pending', 'published', 'unknown')
    ),
    constraint async_recovery_pending_idle_non_negative check (
        pending_idle_ms is null or pending_idle_ms >= 0
    ),
    constraint async_recovery_delivery_count_non_negative check (
        delivery_count is null or delivery_count >= 0
    ),
    constraint async_recovery_resolution_time check (
        (state = 'resolved') = (resolved_at is not null)
    )
);

create index async_recovery_cases_state_observed_idx
    on async_recovery_cases (state, observed_at desc, case_id desc);

create index async_recovery_cases_run_observed_idx
    on async_recovery_cases (tenant_id, run_id, observed_at desc, case_id desc);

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

        if old.async_dispatch_status = new.async_dispatch_status
            and old.async_stream_id is not distinct from new.async_stream_id
            and old.async_dispatch_attempted_at is not distinct from new.async_dispatch_attempted_at
            and old.async_published_at is not distinct from new.async_published_at then
            null;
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
                if old.status not in ('queued', 'canceled') or new.status <> old.status
                    or old.async_dispatch_attempted_at is null
                    or old.async_stream_id is not null
                    or old.async_published_at is not null
                    or new.async_dispatch_attempted_at is distinct from old.async_dispatch_attempted_at then
                    raise exception 'invalid async dispatch fact transition' using errcode = '23514';
                end if;
            else
                raise exception 'invalid async dispatch fact transition' using errcode = '23514';
            end if;
        elsif old.async_dispatch_status = 'unknown' and new.async_dispatch_status = 'published' then
            -- 只有恢复流程拿到完整 Redis 正向证据时，才能把 unknown 单向确认成 published。
            if old.status not in ('queued', 'canceled') or new.status <> old.status
                or old.async_dispatch_attempted_at is null
                or old.async_stream_id is not null
                or old.async_published_at is not null
                or new.async_dispatch_attempted_at is distinct from old.async_dispatch_attempted_at then
                raise exception 'invalid async publish confirmation' using errcode = '23514';
            end if;
        elsif old.async_dispatch_status is distinct from new.async_dispatch_status
            or old.async_stream_id is distinct from new.async_stream_id
            or old.async_dispatch_attempted_at is distinct from new.async_dispatch_attempted_at
            or old.async_published_at is distinct from new.async_published_at then
            raise exception 'async dispatch fact is immutable' using errcode = '23514';
        end if;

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
