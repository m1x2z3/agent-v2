-- 第六周第二阶段：create_issue 人工审批单。只支持 v1，不执行 Issue 写入。
create table approvals (
    approval_id         text        not null,
    tenant_id           text        not null,
    requester_user_id   text        not null,
    approver_user_id    text        not null,
    idempotency_key     text        not null,
    operation_id        text        not null,
    tool_name           text        not null,
    tool_version        integer     not null,
    target_kind         text        not null,
    require_absent      boolean     not null,
    issue_id            text        not null,
    title               text        not null,
    description         text        not null,
    kind                text        not null,
    initial_status      text        not null,
    assignee            text,
    binding_hash        text        not null,
    status              text        not null,
    created_at          timestamptz not null,
    expires_at          timestamptz not null,
    decided_at          timestamptz,
    decided_by          text,
    constraint approvals_id_valid check (approval_id ~ '^apr_[0-9a-f]{32}$'),
    constraint approvals_tenant_fk foreign key (tenant_id) references tenants (id),
    constraint approvals_requester_fk foreign key (requester_user_id) references users (id),
    constraint approvals_approver_fk foreign key (approver_user_id) references users (id),
    constraint approvals_decider_fk foreign key (decided_by) references users (id),
    constraint approvals_not_self check (requester_user_id <> approver_user_id),
    constraint approvals_request_key_valid check (idempotency_key collate "C" ~ '^[!-~]{1,128}$'),
    constraint approvals_operation_valid check (operation_id ~ '^op_[0-9a-f]{32}$'),
    constraint approvals_tool_v1 check (tool_name = 'create_issue' and tool_version = 1),
    constraint approvals_target_v1 check (target_kind = 'local_issue' and require_absent),
    constraint approvals_issue_valid check (issue_id ~ '^NEW-[0-9a-f]{32}$'),
    constraint approvals_title_valid check (btrim(title) <> '' and char_length(title) <= 200),
    constraint approvals_description_valid check (btrim(description) <> '' and octet_length(description) <= 4096),
    constraint approvals_kind_valid check (kind in ('bug', 'requirement')),
    constraint approvals_status_valid check (status in ('pending', 'approved', 'rejected')),
    constraint approvals_initial_status check (initial_status = 'open'),
    constraint approvals_assignee_v1 check (assignee is null),
    constraint approvals_binding_valid check (binding_hash ~ '^[0-9a-f]{64}$'),
    constraint approvals_expiry check (isfinite(created_at) and expires_at = created_at + interval '24 hours'),
    constraint approvals_decision_fields check (
        (status = 'pending' and decided_at is null and decided_by is null)
        or
        (status in ('approved', 'rejected') and decided_at is not null and decided_by is not null
            and decided_by = approver_user_id and created_at <= decided_at and decided_at < expires_at)
    ),
    -- 合法身份组合可能超过 B-tree 索引行上限。哈希仅定位候选，冲突由完整
    -- 非空字段数组等值复核，避免截短身份或将不同团队的哈希碰撞当成同一单。
    constraint approvals_id_uq exclude using hash ((array[tenant_id, approval_id]) with =),
    constraint approvals_request_key_uq exclude using hash ((array[tenant_id, requester_user_id, idempotency_key]) with =),
    constraint approvals_operation_uq exclude using hash ((array[tenant_id, operation_id]) with =)
);

-- 只允许 pending 插入、一次 pending -> approved/rejected，并保护全部绑定字段。
create function approvals_guard() returns trigger
language plpgsql
as $$
begin
    if tg_op = 'DELETE' then
        raise exception 'approval rows are immutable' using errcode = '23514';
    end if;
    if tg_op = 'INSERT' then
        if new.status <> 'pending' or new.decided_at is not null or new.decided_by is not null then
            raise exception 'approval must start pending' using errcode = '23514';
        end if;
        return new;
    end if;
    if old.status <> 'pending' then
        raise exception 'approval is already decided' using errcode = '23514';
    end if;
    if new.status not in ('approved', 'rejected') or new.decided_at is null or new.decided_by is null then
        raise exception 'approval decision is incomplete' using errcode = '23514';
    end if;
    if new.approval_id is distinct from old.approval_id
        or new.tenant_id is distinct from old.tenant_id
        or new.requester_user_id is distinct from old.requester_user_id
        or new.approver_user_id is distinct from old.approver_user_id
        or new.idempotency_key is distinct from old.idempotency_key
        or new.operation_id is distinct from old.operation_id
        or new.tool_name is distinct from old.tool_name
        or new.tool_version is distinct from old.tool_version
        or new.target_kind is distinct from old.target_kind
        or new.require_absent is distinct from old.require_absent
        or new.issue_id is distinct from old.issue_id
        or new.title is distinct from old.title
        or new.description is distinct from old.description
        or new.kind is distinct from old.kind
        or new.initial_status is distinct from old.initial_status
        or new.assignee is distinct from old.assignee
        or new.binding_hash is distinct from old.binding_hash
        or new.created_at is distinct from old.created_at
        or new.expires_at is distinct from old.expires_at then
        raise exception 'approval binding is immutable' using errcode = '23514';
    end if;
    if new.decided_by <> old.approver_user_id then
        raise exception 'only the designated approver may decide' using errcode = '23514';
    end if;
    return new;
end;
$$;

create trigger approvals_guard_trigger
before insert or update or delete on approvals
for each row execute function approvals_guard();
