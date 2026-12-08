# 执行与持久化

POST /agent 是不落库的临时执行。POST /conversations/{id}/runs 在第一个事务里写用户消息和 running Run，事务外同步执行 Agent，再在第二个事务中一起保存 assistant 消息、工具记录、摘要、Token、文档引用快照和成功终态。两个事务各自原子，但整个模型执行不在一个数据库事务内。

# 幂等请求

创建或重放 Run 的 POST 必须携带 Idempotency-Key，长度为 1 到 128 字节，每字节为可见 ASCII。同租户、同键、同会话、同问题、同模式才是相同逻辑请求。已结束 Run 返回原结果；仍 running 返回 409 RUN_IN_PROGRESS。同键换会话、问题或模式返回 409 IDEMPOTENCY_CONFLICT。

# 历史结果

GET /runs/{run_id} 和终态幂等重放读取已保存的答案、工具与引用快照，不重新调用模型或检索。文档当前版本发生变化后，旧 Run 的引用仍指向执行时版本。查询到损坏的引用快照返回错误，不丢弃元数据后伪装成成功。

# 收尾失败

成功收尾过程中明确回滚时，事务内的消息、工具和引用写入整体撤销。收尾持久化失败时 HTTP 返回 500 RUN_PERSISTENCE_FAILED，Run 可能仍是 running；提交结果不确定时不能断言数据一定未提交。系统不会自动再执行 FailRun、补偿或恢复模型执行，应查询已有 Run 核对。
