-- 旧版允许无审批的草拟失败使用任意错误码。检查到冲突时停止升级，不改写历史。
-- 与替换函数共用迁移事务，避免检查后仍有旧写入提交。
lock table agent_runs in share mode;
do $$
begin
    if exists (
        select 1 from agent_runs
        where mode = 'create_issue' and error_code = 'ISSUE_WRITE_NOT_COMMITTED'
    ) then
        raise exception 'workflow reconciliation code already in use' using errcode = '23514';
    end if;
end;
$$;

-- 沿用 0012 的两个延迟触发器，按原键重读最终组合。核对失败只能在原审批到期后落库。
create or replace function check_workflow_pair() returns trigger
language plpgsql
as $$
declare
    rid text;
    consistent boolean;
begin
    if tg_table_name = 'agent_runs' then
        rid := new.id;
    else
        rid := new.run_id;
    end if;
    select case
        when a.run_id is null then r.status in ('running','need_input','failed','canceled')
            and coalesce(r.error_code,'') not in ('APPROVAL_REJECTED','APPROVAL_EXPIRED',
                'ISSUE_EXECUTION_PRECONDITION_FAILED','ISSUE_WRITE_NOT_COMMITTED')
        when a.requester_user_id is distinct from r.created_by
            or a.approver_user_id is distinct from r.approver_user_id then false
        when a.status = 'pending' then r.status = 'waiting_approval'
        when a.status = 'rejected' then r.status = 'canceled' and r.error_code = 'APPROVAL_REJECTED'
        when a.status = 'approved' then r.status in ('pending_verification','succeeded')
            or (r.status = 'failed' and r.error_code in ('APPROVAL_EXPIRED','ISSUE_EXECUTION_PRECONDITION_FAILED'))
            or (r.status = 'failed' and r.error_code = 'ISSUE_WRITE_NOT_COMMITTED'
                and r.error_stage = 'reconciliation' and r.error_op = 'verify'
                and isfinite(r.finished_at) and r.finished_at >= a.expires_at)
        else false end
    into consistent
    from agent_runs r
    left join approvals a on a.run_id is not null and array[a.tenant_id,a.run_id] = array[r.tenant_id,r.id]
    where r.tenant_id = new.tenant_id and r.id = rid and r.mode = 'create_issue';
    if consistent is not true then
        raise exception 'inconsistent workflow approval' using errcode = '23514';
    end if;
    return null;
end;
$$;
