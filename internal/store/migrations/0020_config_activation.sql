-- 第八周第二阶段第一步：全局配置激活指针。
-- 配置版本保持不可变；当前指针独立存储，激活/回滚只替换指向的版本。

create table config_activation (
    scope              text primary key,
    version_id         text not null,
    revision           bigint not null,
    manifest_hash      text not null,
    activated_at       timestamptz not null default clock_timestamp(),
    activated_by       text not null,
    constraint config_activation_scope_valid check (
        scope = 'global'
    ),
    constraint config_activation_version_id_valid check (
        version_id ~ '^cfg_[0-9a-f]{32}$'
    ),
    constraint config_activation_revision_valid check (
        revision > 0
    ),
    constraint config_activation_manifest_hash_valid check (
        manifest_hash ~ '^[0-9a-f]{64}$'
    ),
    constraint config_activation_activated_by_valid check (
        activated_by = 'config-admin'
    ),
    constraint config_activation_version_fk
        foreign key (version_id) references config_versions(version_id)
);

create function config_activation_binding_guard() returns trigger
language plpgsql
as $$
declare
    target_revision bigint;
    target_hash text;
begin
    select revision, manifest_hash
      into target_revision, target_hash
      from config_versions
     where version_id = new.version_id
       and scope = new.scope
     for share;

    if not found
        or new.revision is distinct from target_revision
        or new.manifest_hash is distinct from target_hash then
        raise exception 'config activation binding mismatch' using errcode = '23514';
    end if;
    return new;
end;
$$;

create trigger config_activation_binding_guard_trigger
before insert or update on config_activation
for each row execute function config_activation_binding_guard();

create index config_activation_version_idx
    on config_activation (version_id);
