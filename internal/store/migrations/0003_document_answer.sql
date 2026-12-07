-- 旧 Run 保持自动模式；历史记录不补造引用。
alter table agent_runs
    add column mode text not null default 'auto',
    add column document_answer jsonb,
    add constraint agent_runs_mode_check check (mode in ('auto', 'documents')),
    add constraint agent_runs_document_answer_check check (
        case when mode = 'documents' and status = 'succeeded'
            then document_answer is not null and jsonb_typeof(document_answer) = 'object'
            else document_answer is null
        end
    );
