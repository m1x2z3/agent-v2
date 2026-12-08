-- 第 4 周第 1 阶段：本地账号、团队和成员关系；不向旧业务表添加身份外键。
-- 这里只建结构，不创建 Owner/local 团队；首次初始化由后续本机维护事务完成。
create table users (
    id            text        primary key,
    username      text collate "C" not null,
    password_hash text        not null,
    disabled      boolean     not null default false,
    created_at    timestamptz not null default now(),
    updated_at    timestamptz not null default now(),
    constraint users_id_not_blank check (btrim(id) <> ''),
    constraint users_username_unique unique (username),
    -- 数据库不替调用方做规范化：拒绝大写、空白、控制字符及非 ASCII 输入。
    constraint users_username_valid check (
        username ~ '^[!-~]{3,64}$' and username = lower(username)
    ),
    -- 哈希算法、格式及参数由密码组件严格校验，不在数据库内实现密码算法。
    constraint users_password_hash_not_blank check (btrim(password_hash) <> '')
);

create table tenants (
    id         text        primary key,
    name       text        not null,
    created_by text        not null,
    created_at timestamptz not null default now(),
    updated_at timestamptz not null default now(),
    constraint tenants_id_not_blank check (btrim(id) <> ''),
    constraint tenants_name_not_blank check (btrim(name) <> ''),
    constraint tenants_creator_fk foreign key (created_by) references users (id)
);

create table memberships (
    user_id    text        not null,
    tenant_id  text        not null,
    role       text        not null,
    created_at timestamptz not null default now(),
    updated_at timestamptz not null default now(),
    -- 用户的团队列表与指定用户/团队身份都由此主键索引支持，不增加重复索引。
    primary key (user_id, tenant_id),
    constraint memberships_user_fk foreign key (user_id) references users (id),
    constraint memberships_tenant_fk foreign key (tenant_id) references tenants (id),
    constraint memberships_role_valid check (role in ('viewer', 'developer', 'maintainer', 'admin'))
);

-- 无级联删除、认证 Token 表或触发器。创建者不变及 updated_at 更新由后续 Store
-- 写入契约保证；不宣称这些行级约束能阻止持有数据库写权限者直接改写数据。
