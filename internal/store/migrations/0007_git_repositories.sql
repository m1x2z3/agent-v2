-- 第 4 周第 4 阶段：本地 Git 仓库登记表。这里只建结构，
-- 不插入默认仓库、不认领 old 环境绑定，也不自动选择 local 或当前目录。
create table git_repositories (
    repository_id      text        primary key,
    tenant_id          text        not null,
    name               text        not null,
    local_path         text        not null,
    directory_identity text        not null,
    enabled            boolean     not null default true,
    created_at         timestamptz not null default now(),
    updated_at         timestamptz not null default now(),
    -- 仓库 ID 是公开稳定别名：1～64 字节小写字母/数字开头，其余允许 _ 和 -。
    constraint git_repositories_id_valid check (
        octet_length(repository_id) between 1 and 64
        and repository_id ~ '^[a-z0-9][a-z0-9_-]{0,63}$'
    ),
    -- 一个团队可登记多个仓库；这里只保证归属团队存在，不设置团队单列唯一。
    constraint git_repositories_tenant_fk foreign key (tenant_id) references tenants (id),
    constraint git_repositories_name_valid check (
        btrim(name) <> '' and char_length(name) <= 200
    ),
    -- 路径与目录身份都由登记端规范化/读取；停用不释放唯一约束。
    constraint git_repositories_path_valid check (
        btrim(local_path) <> '' and octet_length(local_path) <= 2048
    ),
    constraint git_repositories_path_unique unique (local_path),
    constraint git_repositories_identity_valid check (
        octet_length(directory_identity) between 1 and 128
        and directory_identity ~ '^[0-9]+:[0-9]+$'
    ),
    constraint git_repositories_identity_unique unique (directory_identity)
);
