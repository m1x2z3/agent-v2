-- 第 3 周第 2 阶段：文档、不可变版本与向量 Chunk。
-- 扩展由环境准备负责；迁移只检查，不自动安装、升级或删除全局扩展。
do $$
begin
    if not exists (
        select 1
        from pg_catalog.pg_extension e
        join pg_catalog.pg_namespace n on n.oid = e.extnamespace
        where e.extname = 'vector' and e.extversion = '0.8.7' and n.nspname = 'public'
    ) then
        raise exception using
            errcode = '55000',
            message = 'documents require vector 0.8.7 in public';
    end if;
end
$$;

create table documents (
    tenant_id          text        not null,
    id                 text        not null,
    current_version_id text        not null,
    revision           bigint      not null default 1,
    created_at         timestamptz not null default now(),
    updated_at         timestamptz not null default now(),
    primary key (tenant_id, id),
    constraint documents_tenant_not_blank check (btrim(tenant_id) <> ''),
    constraint documents_id_valid check (id collate "C" ~ '^[A-Za-z0-9._-]{1,128}$'),
    constraint documents_current_version_valid
        check (current_version_id collate "C" ~ '^[0-9a-f]{64}$'),
    constraint documents_revision_positive check (revision > 0)
);

create table document_versions (
    tenant_id            text        not null,
    document_id          text        not null,
    id                   text        not null,
    format               text        not null,
    content              text        not null,
    file_hash            text        not null,
    chunking_strategy    text        not null,
    embedding_model      text        not null,
    embedding_digest     text        not null,
    embedding_dimensions integer     not null,
    chunk_count          integer     not null,
    created_at           timestamptz not null default now(),
    primary key (tenant_id, document_id, id),
    constraint document_versions_document_fk
        foreign key (tenant_id, document_id) references documents (tenant_id, id),
    constraint document_versions_id_valid check (id collate "C" ~ '^[0-9a-f]{64}$'),
    constraint document_versions_format_valid check (format in ('markdown', 'text')),
    constraint document_versions_content_valid
        check (octet_length(content) between 1 and 1048576 and content ~ '[^[:space:]]'),
    constraint document_versions_hash_valid check (file_hash collate "C" ~ '^[0-9a-f]{64}$'),
    constraint document_versions_strategy_not_blank check (btrim(chunking_strategy) <> ''),
    constraint document_versions_model_not_blank check (btrim(embedding_model) <> ''),
    constraint document_versions_digest_valid check (embedding_digest collate "C" ~ '^[0-9a-f]{64}$'),
    constraint document_versions_dimensions_valid check (embedding_dimensions = 1024),
    constraint document_versions_chunk_count_valid check (chunk_count between 1 and 512)
);

-- 首次导入先插入文档，再插入版本；直到提交才核对当前版本，禁止提交悬空或跨归属指针。
alter table documents add constraint documents_current_version_fk
    foreign key (tenant_id, id, current_version_id)
    references document_versions (tenant_id, document_id, id)
    deferrable initially deferred;

create table chunks (
    tenant_id    text                not null,
    document_id  text                not null,
    version_id   text                not null,
    sequence     integer             not null,
    heading_path text[]              not null default '{}',
    start_byte   integer             not null,
    end_byte     integer             not null,
    start_line   integer             not null,
    end_line     integer             not null,
    content      text                not null,
    embedding    public.vector(1024) not null,
    primary key (tenant_id, document_id, version_id, sequence),
    constraint chunks_version_fk
        foreign key (tenant_id, document_id, version_id)
        references document_versions (tenant_id, document_id, id),
    constraint chunks_sequence_valid check (sequence between 1 and 512),
    constraint chunks_heading_path_valid check (
        cardinality(heading_path) = 0 or (
            array_ndims(heading_path) = 1 and array_lower(heading_path, 1) = 1
            and cardinality(heading_path) <= 6 and array_position(heading_path, null) is null
        )
    ),
    -- 字节区间为 [start_byte, end_byte)，行号从 1 开始且两端包含。
    constraint chunks_byte_range_valid
        check (start_byte >= 0 and end_byte > start_byte and end_byte <= 1048576),
    constraint chunks_line_range_valid check (start_line >= 1 and end_line >= start_line),
    constraint chunks_content_valid check (
        octet_length(content) between 1 and 4096
        and octet_length(content) = end_byte - start_byte
        and content ~ '[^[:space:]]'
    )
);

-- 不建级联删除、向量索引或触发器。版本不可变、Chunk 完整性与原文匹配、
-- revision 递增及原子发布由后续 Store 写入流程保证，不能只靠这些行级约束宣称实现。
