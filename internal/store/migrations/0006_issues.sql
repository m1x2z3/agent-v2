-- 第 4 周第 3 阶段：合成 Issue 只读数据。这里只建结构，
-- 不插入种子、不修改旧表，也不为编号建立跨团队唯一约束。
create table issues (
    tenant_id   text        not null,
    issue_id    text        not null,
    title       text        not null,
    description text        not null,
    kind        text        not null,
    status      text        not null,
    assignee    text,
    created_at  timestamptz not null default now(),
    updated_at  timestamptz not null default now(),
    -- 团队与编号共同构成主键；不同团队可以使用相同编号。
    primary key (tenant_id, issue_id),
    -- 团队删除不级联清理 Issue；缺少团队时插入直接失败。
    constraint issues_tenant_fk foreign key (tenant_id) references tenants (id),
    -- 编号原样匹配 1～64 字节 ASCII 字母、数字、下划线或连字符。
    constraint issues_id_valid check (issue_id ~ '^[A-Za-z0-9_-]{1,64}$'),
    constraint issues_title_valid check (
        btrim(title) <> '' and char_length(title) <= 200
    ),
    -- 描述限制按 UTF-8 字节数，不按字符数；空内容与纯空白都拒绝。
    constraint issues_description_valid check (
        btrim(description) <> '' and octet_length(description) <= 4096
    ),
    constraint issues_kind_valid check (kind in ('bug', 'requirement')),
    constraint issues_status_valid check (
        status in ('open', 'in_progress', 'resolved', 'closed')
    ),
    -- 负责人只表示合成显示名称，允许 NULL 或空字符串，最多 64 字符。
    constraint issues_assignee_valid check (
        assignee is null or char_length(assignee) <= 64
    )
);
