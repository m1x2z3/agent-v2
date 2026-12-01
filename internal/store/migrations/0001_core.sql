-- 第 2 周第 1 阶段核心表：conversations / messages / agent_runs / tool_calls。
-- 共同约定：timestamptz；ID 使用 text；所有业务表带 tenant_id；不建级联删除。

create table if not exists conversations (
    tenant_id  text        not null,
    id         text        not null,
    title      text        not null default '',
    created_at timestamptz not null default now(),
    updated_at timestamptz not null default now(),
    primary key (tenant_id, id),
    constraint conversations_tenant_not_blank check (btrim(tenant_id) <> ''),
    constraint conversations_id_not_blank check (btrim(id) <> '')
);

create index if not exists conversations_tenant_created_idx
    on conversations (tenant_id, created_at, id);

create table if not exists messages (
    tenant_id       text        not null,
    conversation_id text        not null,
    id              text        not null,
    sequence        bigint      not null,
    role            text        not null,
    content         text        not null,
    created_at      timestamptz not null default now(),
    primary key (tenant_id, conversation_id, id),
    constraint messages_conversation_fk
        foreign key (tenant_id, conversation_id) references conversations (tenant_id, id),
    constraint messages_sequence_unique unique (tenant_id, conversation_id, sequence),
    constraint messages_sequence_positive check (sequence > 0),
    constraint messages_role_valid check (role in ('user', 'assistant')),
    constraint messages_tenant_not_blank check (btrim(tenant_id) <> ''),
    constraint messages_conversation_id_not_blank check (btrim(conversation_id) <> ''),
    constraint messages_id_not_blank check (btrim(id) <> ''),
    constraint messages_content_not_blank check (btrim(content) <> '')
);

create table if not exists agent_runs (
    tenant_id            text        not null,
    id                   text        not null,
    conversation_id      text        not null,
    user_message_id      text        not null,
    assistant_message_id text        null,
    request_id           text        not null,
    idempotency_key      text        not null,
    status               text        not null,
    model                text        not null,
    analysis_summary     text        null,
    error_code           text        null,
    error_stage          text        null,
    error_op             text        null,
    prompt_tokens        bigint      null,
    completion_tokens    bigint      null,
    total_tokens         bigint      null,
    created_at           timestamptz not null default now(),
    finished_at          timestamptz null,
    primary key (tenant_id, id),
    constraint agent_runs_conversation_fk
        foreign key (tenant_id, conversation_id) references conversations (tenant_id, id),
    constraint agent_runs_user_message_fk
        foreign key (tenant_id, conversation_id, user_message_id)
        references messages (tenant_id, conversation_id, id),
    constraint agent_runs_assistant_message_fk
        foreign key (tenant_id, conversation_id, assistant_message_id)
        references messages (tenant_id, conversation_id, id),
    constraint agent_runs_idempotency_unique unique (tenant_id, idempotency_key),
    constraint agent_runs_request_unique unique (tenant_id, request_id),
    constraint agent_runs_status_valid
        check (status in ('running', 'succeeded', 'failed', 'canceled')),
    constraint agent_runs_finished_at_matches_status
        check ((status = 'running') = (finished_at is null)),
    constraint agent_runs_succeeded_has_assistant
        check (status <> 'succeeded' or assistant_message_id is not null),
    constraint agent_runs_error_code_matches_status
        check ((status in ('failed', 'canceled')) = (error_code is not null)),
    constraint agent_runs_tokens_non_negative
        check (
            (prompt_tokens is null or prompt_tokens >= 0)
            and (completion_tokens is null or completion_tokens >= 0)
            and (total_tokens is null or total_tokens >= 0)
        ),
    constraint agent_runs_tenant_not_blank check (btrim(tenant_id) <> ''),
    constraint agent_runs_id_not_blank check (btrim(id) <> ''),
    constraint agent_runs_conversation_id_not_blank check (btrim(conversation_id) <> ''),
    constraint agent_runs_user_message_id_not_blank check (btrim(user_message_id) <> ''),
    constraint agent_runs_request_id_not_blank check (btrim(request_id) <> ''),
    constraint agent_runs_idempotency_key_not_blank check (btrim(idempotency_key) <> ''),
    constraint agent_runs_model_not_blank check (btrim(model) <> '')
);

create index if not exists agent_runs_tenant_conversation_created_idx
    on agent_runs (tenant_id, conversation_id, created_at, id);

create table if not exists tool_calls (
    tenant_id  text        not null,
    run_id     text        not null,
    id         text        not null,
    sequence   integer     not null,
    tool_name  text        not null,
    arguments  jsonb       not null,
    output     jsonb       not null,
    created_at timestamptz not null default now(),
    primary key (tenant_id, run_id, id),
    constraint tool_calls_run_fk
        foreign key (tenant_id, run_id) references agent_runs (tenant_id, id),
    constraint tool_calls_sequence_unique unique (tenant_id, run_id, sequence),
    constraint tool_calls_sequence_positive check (sequence > 0),
    constraint tool_calls_arguments_object check (jsonb_typeof(arguments) = 'object'),
    constraint tool_calls_output_object check (jsonb_typeof(output) = 'object'),
    constraint tool_calls_tenant_not_blank check (btrim(tenant_id) <> ''),
    constraint tool_calls_run_id_not_blank check (btrim(run_id) <> ''),
    constraint tool_calls_id_not_blank check (btrim(id) <> ''),
    constraint tool_calls_tool_name_not_blank check (btrim(tool_name) <> '')
);
