-- 第八周第一阶段：不可变配置版本记录。
-- 本迁移只建立配置版本存储，不创建激活指针，不改变 Run 或现有业务状态机。

create table config_versions (
    version_id      text primary key,
    revision        bigint generated always as identity unique,
    scope           text not null,
    -- 使用 json 而不是 jsonb，保留 config 包生成的规范字节顺序，保证摘要可复核。
    manifest        json not null,
    manifest_hash   text not null,
    created_at      timestamptz not null default clock_timestamp(),
    created_by      text not null,
    constraint config_versions_version_id_valid check (
        version_id ~ '^cfg_[0-9a-f]{32}$'
    ),
    constraint config_versions_scope_valid check (
        scope = 'global'
    ),
    constraint config_versions_manifest_valid check (
        jsonb_typeof(manifest::jsonb) = 'object'
        and octet_length(manifest::text) <= 65536
    ),
    constraint config_versions_manifest_hash_valid check (
        manifest_hash ~ '^[0-9a-f]{64}$'
    ),
    constraint config_versions_created_by_valid check (
        created_by = 'config-admin'
    )
);

create unique index config_versions_scope_hash_uq
    on config_versions (scope, manifest_hash);

create index config_versions_scope_revision_idx
    on config_versions (scope, revision desc, version_id desc);
