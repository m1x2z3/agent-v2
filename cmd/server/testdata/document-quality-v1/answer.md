# 模式选择

POST /agent 和 POST /conversations/{id}/runs 都接受 mode。省略 mode 或传 auto，运行原自动工具决策链；传 documents 才进入独立文档链。null、空串、错误类型和未知模式都返回 400。文档链发生错误时不回退到 auto。

# 文档链调用顺序

documents 先调用分析模型生成摘要和短查询，再固定执行一次 search_project_docs。有候选时再调用一次回答模型，无候选时跳过回答模型。因此一次正常非空检索路径调用两次对话模型，空候选路径只调用一次；对话 Usage 不含 Embedding 计量。

# 两种拒答

检索成功但没有候选时，程序直接返回 refused，reason 为 no_results。有候选但回答模型认为证据不足时，返回 refused，reason 为 insufficient_evidence。两类拒答的 citations 都是非 null 空数组，回答文案由程序固定生成；合法拒答属于成功执行，不是供应商或检索故障。

# 引用校验

正常回答必须包含 1 到 3 条不重复引用。程序将 document_id、version_id、sequence 精确匹配到本次实际交给模型的工具证据，不能引用被裁掉的片段。标题路径、字节和行号坐标由程序从匹配片段复制，不由模型编造。归属验证不证明片段在语义上支持每个事实；非法引用返回执行错误，不能降级为成功拒答。
