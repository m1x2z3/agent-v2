-- 第六周第一阶段：把只读种子与内部创建分开，并保留不可变创建证据。
-- 不改 0001～0009 的历史字节；存量行统一标记为 seed。
alter table issues add column source text;
update issues set source = 'seed';
alter table issues alter column source set not null;
alter table issues add constraint issues_source_valid check (source in ('seed', 'created'));

alter table issues add column created_by text;
alter table issues add column create_operation_id text;
alter table issues add column create_tool_version integer;

alter table issues add constraint issues_created_by_fk foreign key (created_by) references users (id);
alter table issues add constraint issues_create_operation_valid check (
    create_operation_id is null or create_operation_id ~ '^op_[0-9a-f]{32}$'
);
-- 两个来源的元数据必须整套存在或整套为空，不能留下半套创建证据。
alter table issues add constraint issues_creation_metadata check (
    (source = 'seed' and created_by is null and create_operation_id is null and create_tool_version is null)
    or
    (source = 'created' and created_by is not null and create_operation_id is not null
        and create_tool_version is not null and create_tool_version = 1
        and issue_id ~ '^NEW-[0-9a-f]{32}$' and status = 'open' and assignee is null)
);
create unique index issues_tenant_operation_uidx
    on issues (tenant_id, create_operation_id)
    where source = 'created';
