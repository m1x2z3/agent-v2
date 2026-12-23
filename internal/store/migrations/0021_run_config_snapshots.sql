-- 第八周第二阶段第三步：Run 创建时固定配置版本快照。
-- 历史 Run 可以没有快照；本迁移只要求新建的配置驱动 Run 写入完整绑定。

alter table agent_runs
    add column config_version_id text,
    add column config_revision bigint,
    add column config_manifest_hash text;

alter table agent_runs
    add constraint agent_runs_config_snapshot_complete check (
        (
            config_version_id is null
            and config_revision is null
            and config_manifest_hash is null
        )
        or
        (
            config_version_id ~ '^cfg_[0-9a-f]{32}$'
            and config_revision > 0
            and config_manifest_hash ~ '^[0-9a-f]{64}$'
        )
    ),
    add constraint agent_runs_config_snapshot_fk
        foreign key (config_version_id) references config_versions(version_id);

create function agent_runs_config_snapshot_guard() returns trigger
language plpgsql
as $$
declare
    target_revision bigint;
    target_hash text;
    target_model text;
begin
    if new.config_version_id is null
        and new.config_revision is null
        and new.config_manifest_hash is null then
        if tg_op = 'UPDATE' and (
            old.config_version_id is not null
            or old.config_revision is not null
            or old.config_manifest_hash is not null
        ) then
            raise exception 'run config snapshot is immutable' using errcode = '23514';
        end if;
        return new;
    end if;

    if new.config_version_id is null
        or new.config_revision is null
        or new.config_manifest_hash is null then
        raise exception 'run config snapshot is incomplete' using errcode = '23514';
    end if;

    if tg_op = 'UPDATE' and (
        old.config_version_id is distinct from new.config_version_id
        or old.config_revision is distinct from new.config_revision
        or old.config_manifest_hash is distinct from new.config_manifest_hash
    ) then
        raise exception 'run config snapshot is immutable' using errcode = '23514';
    end if;

    select revision, manifest_hash, manifest->'model'->>'name'
      into target_revision, target_hash, target_model
      from config_versions
     where version_id = new.config_version_id;

    if not found
        or new.config_revision is distinct from target_revision
        or new.config_manifest_hash is distinct from target_hash
        or new.model is distinct from target_model then
        raise exception 'run config snapshot binding mismatch' using errcode = '23514';
    end if;
    return new;
end;
$$;

create trigger agent_runs_config_snapshot_guard_trigger
before insert or update on agent_runs
for each row execute function agent_runs_config_snapshot_guard();

create index agent_runs_config_version_idx
    on agent_runs (config_version_id);
