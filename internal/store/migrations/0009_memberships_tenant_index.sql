-- 第四周第六阶段：团队成员分页索引；不新增表、不修改历史成员数据。
-- 与 ListTeamMembers 的团队过滤、用户 ID C 排序和游标比较保持一致。
create index memberships_tenant_user_c_idx
    on memberships (tenant_id, user_id collate "C");
