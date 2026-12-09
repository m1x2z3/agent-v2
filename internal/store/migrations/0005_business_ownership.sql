-- 历史记录保持 NULL，归属只能由后续显式认领命令补齐；迁移不指定默认用户。
-- NOT VALID 不检查既有行，但新增或更新后的行必须有创建者，不能继续产生无归属数据。
alter table conversations
    add column created_by text,
    add constraint conversations_creator_required
        check (created_by is not null) not valid,
    add constraint conversations_creator_fk
        foreign key (created_by) references users (id),
    add constraint conversations_owner_unique
        unique (tenant_id, id, created_by);

-- 复合外键保证 Run 与会话的团队和创建者一致，创建者的用户有效性由会话外键保证。
-- 保留原会话外键：历史 Run 的 created_by 为 NULL 时，复合外键不检查该行，
-- 原外键仍保证它必须关联同团队的真实会话。消息和工具记录继续从父资源继承归属。
alter table agent_runs
    add column created_by text,
    add constraint agent_runs_creator_required
        check (created_by is not null) not valid,
    add constraint agent_runs_conversation_owner_fk
        foreign key (tenant_id, conversation_id, created_by)
        references conversations (tenant_id, id, created_by);

-- 同团队内不同用户可以使用相同幂等键；同一用户跨会话仍不能复用键。
-- NULL 归属的历史 Run 暂不参与用户级去重，显式认领时若冲突，由认领事务整体回滚。
-- 迁移执行器在同一事务中替换约束并登记版本，不暴露缺少唯一约束的中间状态。
alter table agent_runs
    drop constraint agent_runs_idempotency_unique,
    add constraint agent_runs_idempotency_unique
        unique (tenant_id, created_by, idempotency_key);
