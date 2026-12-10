-- 第四周第五阶段：合成错误日志样例表。这里只建结构与查询索引，
-- 不插入固定样例、不改历史迁移，也不从应用日志或线上平台导入数据。
create table error_logs (
    tenant_id   text        not null,
    log_id      text        not null,
    occurred_at timestamptz not null,
    service     text        not null,
    error_type  text        not null,
    message     text        not null,
    created_at  timestamptz not null default now(),

    -- 团队内编号唯一；不同团队可使用相同编号。
    constraint error_logs_pkey primary key (tenant_id, log_id),
    constraint error_logs_tenant_fk foreign key (tenant_id) references tenants (id),

    -- 日志编号是团队内的稳定标识：1～64 字节 ASCII 字母、数字、下划线或连字符。
    constraint error_logs_log_id_valid check (
        octet_length(log_id) between 1 and 64
        and log_id ~ '^[A-Za-z0-9_-]{1,64}$'
    ),

    -- 按 UTC 校验年份，与应用和哈希一致，不受数据库会话时区跨年影响。
    constraint error_logs_occurred_at_valid check (
        isfinite(occurred_at)
        and extract(year from occurred_at at time zone 'UTC') between 1 and 9999
    ),

    -- 服务与类别是可公开的小写别名，不接受路径、通配符或大小写变体。
    constraint error_logs_service_valid check (
        octet_length(service) between 1 and 64
        and service ~ '^[a-z0-9][a-z0-9_-]{0,63}$'
    ),
    constraint error_logs_error_type_valid check (
        octet_length(error_type) between 1 and 64
        and error_type ~ '^[a-z0-9][a-z0-9_-]{0,63}$'
    ),

    -- 摘要只保留简短非敏感文本；不存堆栈、请求体、凭证或用户内容。
    constraint error_logs_message_valid check (
        btrim(message) <> ''
        and octet_length(message) <= 256
        and message !~ '[[:cntrl:]]'
    )
);

-- 与查询的稳定排序一致：团队、时间倒序、同时间按编号 C 排序倒序。
create index error_logs_tenant_occurred_idx
    on error_logs (tenant_id, occurred_at desc, log_id collate "C" desc);
