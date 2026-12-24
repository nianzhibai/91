-- 视频元数据主表
CREATE TABLE IF NOT EXISTS videos (
    id               TEXT PRIMARY KEY,          -- <drive>-<fileID> 拼接的稳定 ID
    drive_id         TEXT NOT NULL,
    file_id          TEXT NOT NULL,
    file_name        TEXT DEFAULT '',           -- 网盘侧原始文件名，用于同名同大小去重
    content_hash     TEXT DEFAULT '',
    source_mod_time  TEXT NOT NULL DEFAULT '',
    sampled_sha256   TEXT DEFAULT '',           -- 跨网盘统一采样指纹（size + sampled bytes）
    previous_sampled_sha256 TEXT NOT NULL DEFAULT '', -- 修改时间变化后待核对的旧指纹
    fingerprint_status TEXT DEFAULT 'pending',  -- pending / ready / failed
    fingerprint_error  TEXT DEFAULT '',
    parent_id        TEXT,
    ancestor_dir_ids TEXT NOT NULL DEFAULT '',  -- JSON array；扫描起点到直接父目录（含两端）
    ancestor_dir_names TEXT NOT NULL DEFAULT '', -- JSON array；同一路径上的目录名，供标签匹配使用
    dir_name         TEXT DEFAULT '',           -- 所在目录名（扫盘时落库，供标签重算使用）
    dir_path         TEXT NOT NULL DEFAULT '',  -- 扫描根之下的目录链，以 / 连接，由触发器维护，供关键词搜索
    title            TEXT NOT NULL,
    author           TEXT,
    tags             TEXT,                      -- JSON array
    duration_seconds INTEGER DEFAULT 0,
    size_bytes       INTEGER DEFAULT 0,
    ext              TEXT,
    thumbnail_url    TEXT,
    thumbnail_updated_at INTEGER DEFAULT 0,     -- thumbnail-only revision; unrelated metadata must not invalidate image caches
    thumbnail_status TEXT DEFAULT 'pending',    -- pending / ready / failed / skipped
    thumbnail_failures INTEGER DEFAULT 0,        -- consecutive transient thumbnail generation failures
    thumbnail_source TEXT NOT NULL DEFAULT '',  -- generated / provided / custom；只有 generated 的封面会被媒体任务替换
    preview_file_id  TEXT,                      -- deprecated: 旧版回写网盘后的预览视频 file id
    preview_local    TEXT,                      -- 相对于配置的预览目录的文件路径
    preview_updated_at INTEGER DEFAULT 0,       -- preview-only revision; unrelated metadata must not invalidate teaser caches
    preview_status   TEXT DEFAULT 'pending',    -- pending / ready / failed / disabled
    content_signature BLOB,                     -- mediasig 感知签名；源文件内容变化时清空
    media_status     TEXT DEFAULT 'pending',    -- 媒体任务（签名与预览）：pending / ready / failed / stale（待分批续期）
    media_retries    INTEGER DEFAULT 0,         -- 签名缺少计划窗口时的重读次数；未补齐前持续重读
    generation_after INTEGER NOT NULL DEFAULT 0, -- unix ms；生成步骤未能结清时推迟到此时刻再取
    views            INTEGER DEFAULT 0,
    last_viewed_at   INTEGER DEFAULT 0,
    favorites        INTEGER DEFAULT 0,
    comments         INTEGER DEFAULT 0,
    likes            INTEGER DEFAULT 0,
    last_liked_at    INTEGER DEFAULT 0,
    dislikes         INTEGER DEFAULT 0,
    hidden           INTEGER DEFAULT 0,          -- 0 = visible, 1 = legacy hide, 2 = awaiting positive file size
    is_canonical     INTEGER NOT NULL DEFAULT 1, -- derived from visible rows with a file
    tags_manual      INTEGER DEFAULT 0,          -- 1 = user explicitly curated tags
    badges           TEXT,                      -- JSON array
    published_at     INTEGER NOT NULL,          -- unix ms
    created_at       INTEGER NOT NULL,
    updated_at       INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_videos_drive ON videos(drive_id, file_id);
CREATE INDEX IF NOT EXISTS idx_videos_pub   ON videos(published_at DESC);
CREATE INDEX IF NOT EXISTS idx_videos_created ON videos(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_videos_duration ON videos(duration_seconds);
CREATE INDEX IF NOT EXISTS idx_videos_views ON videos(views DESC);

-- Exact per-basis representatives used to project tags from duplicate source
-- rows without collapsing the three independent deduplication relations into
-- one lossy canonical_video_id.
CREATE TABLE IF NOT EXISTS video_dedup_representatives (
    video_id          TEXT NOT NULL,
    basis             TEXT NOT NULL CHECK (basis IN ('self', 'content_hash', 'sampled_sha256', 'file_name_size')),
    representative_id TEXT NOT NULL,
    PRIMARY KEY (video_id, basis)
);

CREATE INDEX IF NOT EXISTS idx_video_dedup_representative
    ON video_dedup_representatives(representative_id, video_id);
CREATE INDEX IF NOT EXISTS idx_video_dedup_vid_rep
    ON video_dedup_representatives(video_id, representative_id);
CREATE INDEX IF NOT EXISTS idx_video_dedup_non_self
    ON video_dedup_representatives(video_id, representative_id)
    WHERE representative_id != video_id;

-- 管理员提交的视频直链后台任务。source_url 只在任务排队或执行期间保留；
-- 进入 completed / failed / canceled 后由状态更新语句立即清空。
CREATE TABLE IF NOT EXISTS remote_upload_jobs (
    sequence           INTEGER PRIMARY KEY AUTOINCREMENT,
    id                 TEXT NOT NULL UNIQUE,
    source_url         TEXT NOT NULL DEFAULT '',
    source_label       TEXT NOT NULL DEFAULT '',
    requested_title    TEXT NOT NULL DEFAULT '',
    resolved_title     TEXT NOT NULL DEFAULT '',
    tags               TEXT NOT NULL DEFAULT '[]',
    state              TEXT NOT NULL
                           CHECK (state IN (
                               'queued', 'downloading', 'validating', 'saving',
                               'completed', 'failed', 'canceled'
                           )),
    bytes_downloaded   INTEGER NOT NULL DEFAULT 0,
    total_bytes        INTEGER NOT NULL DEFAULT 0,
    cancel_requested   INTEGER NOT NULL DEFAULT 0,
    error_message      TEXT NOT NULL DEFAULT '',
    temp_file          TEXT NOT NULL DEFAULT '',
    final_file         TEXT NOT NULL DEFAULT '',
    completed_video_id TEXT NOT NULL DEFAULT '',
    created_at         INTEGER NOT NULL,
    started_at         INTEGER NOT NULL DEFAULT 0,
    updated_at         INTEGER NOT NULL,
    finished_at        INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_remote_upload_jobs_queue
    ON remote_upload_jobs(state, sequence);
CREATE INDEX IF NOT EXISTS idx_remote_upload_jobs_recent
    ON remote_upload_jobs(sequence DESC);
CREATE INDEX IF NOT EXISTS idx_remote_upload_jobs_finished
    ON remote_upload_jobs(finished_at);
CREATE INDEX IF NOT EXISTS idx_remote_upload_jobs_completed_video
    ON remote_upload_jobs(completed_video_id)
    WHERE completed_video_id != '';

-- 视频详情页按“本次访问”记录的一张匿名临时选票。visit_id 由每次页面实例
-- 随机生成，不关联账号、Cookie 或设备；刷新/重新进入会生成新的 visit_id。
-- 保留 none 行可以让取消操作和重复请求保持幂等。
CREATE TABLE IF NOT EXISTS video_reaction_visits (
    video_id   TEXT NOT NULL,
    visit_id   TEXT NOT NULL,
    reaction   TEXT NOT NULL DEFAULT 'none'
                   CHECK (reaction IN ('none', 'like', 'dislike')),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (video_id, visit_id)
);

CREATE INDEX IF NOT EXISTS idx_video_reaction_visits_video
    ON video_reaction_visits(video_id);

-- 账号级视频互动（点赞 / 点踩 / 取消）：按登录账号持久化，支撑跨设备同步与推荐画像。
CREATE TABLE IF NOT EXISTS user_video_reactions (
    user_id    INTEGER NOT NULL,
    video_id   TEXT NOT NULL,
    reaction   TEXT NOT NULL DEFAULT 'none'
                   CHECK (reaction IN ('none', 'like', 'dislike')),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, video_id)
);

CREATE INDEX IF NOT EXISTS idx_user_video_reactions_video
    ON user_video_reactions(video_id);
DROP INDEX IF EXISTS idx_user_video_reactions_user_liked;
DROP INDEX IF EXISTS idx_user_video_reactions_user_active;
CREATE INDEX IF NOT EXISTS idx_user_video_reactions_user_reaction_time
    ON user_video_reactions(user_id, reaction, updated_at DESC)
    WHERE reaction != 'none';

-- 短视频/播放观看事件（本部署遥测日志，按滚动窗口裁剪，仅正向信号驱动推荐画像）。
CREATE TABLE IF NOT EXISTS user_video_events (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id     INTEGER NOT NULL,
    video_id    TEXT NOT NULL,
    source      TEXT NOT NULL DEFAULT 'shorts',
    kind        TEXT NOT NULL CHECK (kind IN ('complete', 'partial', 'skip')),
    watch_ms    INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    loop_count  INTEGER NOT NULL DEFAULT 0,
    created_at  INTEGER NOT NULL
);

DROP INDEX IF EXISTS idx_user_video_events_user_time;
CREATE INDEX IF NOT EXISTS idx_user_video_events_user_time_id
    ON user_video_events(user_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_user_video_events_user_positive
    ON user_video_events(user_id, created_at DESC, id DESC)
    WHERE kind != 'skip';
CREATE INDEX IF NOT EXISTS idx_user_video_events_video
    ON user_video_events(video_id);

-- 账号级本轮已看视频集合（推荐与随机栏目共享；无条数/时间裁剪，轮次结束后清空但不影响兴趣画像）。
CREATE TABLE IF NOT EXISTS user_video_seen (
    user_id  INTEGER NOT NULL,
    video_id TEXT NOT NULL,
    seen_at  INTEGER NOT NULL,
    PRIMARY KEY (user_id, video_id)
);

CREATE INDEX IF NOT EXISTS idx_user_video_seen_user_time
    ON user_video_seen(user_id, seen_at DESC, video_id);
CREATE INDEX IF NOT EXISTS idx_user_video_seen_video
    ON user_video_seen(video_id);

-- 统一标签池
CREATE TABLE IF NOT EXISTS tags (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    label       TEXT NOT NULL UNIQUE COLLATE NOCASE,
    -- 匹配规则 JSON：{"keywords":[],"matchAvCode":bool,"avCodePrefixes":[]}
    -- 普通标签规则为空时按标签名匹配。
    match_rules TEXT NOT NULL DEFAULT '{}',
    source      TEXT NOT NULL DEFAULT 'user',     -- user / generated
    origin      TEXT NOT NULL DEFAULT '',         -- crawler 等来源型标签标记；不参与匹配来源归一
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS video_tags (
    video_id   TEXT NOT NULL,
    tag_id     INTEGER NOT NULL,
    -- auto=规则引擎 / manual=人工 / legacy=旧数据回填 / crawler=爬虫脚本或爬虫名 /
    -- telegram=Telegram 导入来源；番号系列通过 auto 关联
    source     TEXT NOT NULL DEFAULT 'auto',
    evidence   TEXT NOT NULL DEFAULT '',          -- 命中证据，如 "文件名:翘臀"
    created_at INTEGER NOT NULL,
    PRIMARY KEY (video_id, tag_id)
);

CREATE INDEX IF NOT EXISTS idx_video_tags_tag ON video_tags(tag_id);
CREATE INDEX IF NOT EXISTS idx_video_tags_tag_video ON video_tags(tag_id, video_id);
CREATE INDEX IF NOT EXISTS idx_video_tags_crawler
    ON video_tags(tag_id)
    WHERE lower(trim(COALESCE(source, ''))) = 'crawler';
CREATE INDEX IF NOT EXISTS idx_video_tags_retired_source
    ON video_tags(video_id, tag_id)
    WHERE lower(trim(COALESCE(source, ''))) IN ('series', 'propagated', 'llm');

CREATE TRIGGER IF NOT EXISTS cleanup_video_tags_after_video_delete
AFTER DELETE ON videos
BEGIN
    DELETE FROM video_tags WHERE video_id = OLD.id;
END;
CREATE TRIGGER IF NOT EXISTS cleanup_user_video_seen_after_video_delete
AFTER DELETE ON videos
BEGIN
    DELETE FROM user_video_seen WHERE video_id = OLD.id;
END;

-- 用户拉黑或连同源文件删除的视频。源文件本身不再入库；blocks_content=1 时，
-- 任何网盘或爬虫来源的相同内容也不入库，恢复同内容的视频会解除这一拦截。
-- source_deleted=1 表示源文件已删除：记录只拦截内容，移出黑名单即解除拦截。
CREATE TABLE IF NOT EXISTS deleted_videos (
    id                 TEXT PRIMARY KEY,
    drive_id           TEXT NOT NULL DEFAULT '',
    file_id            TEXT NOT NULL DEFAULT '',
    parent_id          TEXT NOT NULL DEFAULT '',
    content_hash       TEXT NOT NULL DEFAULT '',
    sampled_sha256     TEXT NOT NULL DEFAULT '',
    blocks_content     INTEGER NOT NULL DEFAULT 1,
    file_name          TEXT NOT NULL DEFAULT '',
    size_bytes         INTEGER NOT NULL DEFAULT 0,
    reason             TEXT NOT NULL DEFAULT '',
    source_deleted     INTEGER NOT NULL DEFAULT 0,
    canonical_video_id TEXT NOT NULL DEFAULT '',
    restore_requested  INTEGER NOT NULL DEFAULT 0,
    restore_payload    TEXT NOT NULL DEFAULT '',
    asset_cleanup_after INTEGER NOT NULL DEFAULT 0, -- 普通删除的资源清理截止时间；0 表示没有待清理资源
    deleted_at         INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_deleted_videos_drive_file
    ON deleted_videos(drive_id, file_id);
CREATE INDEX IF NOT EXISTS idx_deleted_videos_drive_signature
    ON deleted_videos(drive_id, file_name, size_bytes);

-- Physical source reservations held while a provider delete is in flight.
CREATE TABLE IF NOT EXISTS video_source_removals (
    drive_id   TEXT NOT NULL,
    file_id    TEXT NOT NULL,
    token      TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    PRIMARY KEY (drive_id, file_id)
);

-- Internal decision history, independent of tombstones and public visibility.
-- Snapshots and evidence survive subsequent renames, merges and source removal.
-- Repeated observations of an identical decision update one record.
CREATE TABLE IF NOT EXISTS duplicate_records (
    record_key          TEXT PRIMARY KEY,
    origin              TEXT NOT NULL,
    outcome             TEXT NOT NULL,
    reason              TEXT NOT NULL,
    video_id            TEXT NOT NULL,
    drive_id            TEXT NOT NULL,
    file_id             TEXT NOT NULL,
    file_name           TEXT NOT NULL,
    size_bytes          INTEGER NOT NULL,
    canonical_video_id  TEXT NOT NULL,
    matched_video_id    TEXT NOT NULL,
    selection_reason    TEXT NOT NULL,
    source_snapshot     TEXT NOT NULL,
    canonical_snapshot  TEXT NOT NULL,
    matched_snapshot    TEXT NOT NULL,
    selected_snapshot   TEXT NOT NULL,
    evidence            TEXT NOT NULL,
    first_seen_at       INTEGER NOT NULL,
    last_seen_at        INTEGER NOT NULL,
    occurrences         INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS idx_duplicate_records_source
    ON duplicate_records(drive_id, file_id, last_seen_at);
CREATE INDEX IF NOT EXISTS idx_duplicate_records_reason
    ON duplicate_records(reason, last_seen_at);
CREATE INDEX IF NOT EXISTS idx_duplicate_records_canonical
    ON duplicate_records(canonical_video_id);
CREATE INDEX IF NOT EXISTS idx_duplicate_records_video_outcome
    ON duplicate_records(video_id, outcome);

-- 爬虫源身份和处理结果。协调器在请求详情前查询，
-- 与发现标识关联一起避免反复解析、下载已处理内容。
CREATE TABLE IF NOT EXISTS crawler_seen_sources (
    kind               TEXT NOT NULL,
    drive_id           TEXT NOT NULL,
    source_id          TEXT NOT NULL,
    status             TEXT NOT NULL DEFAULT 'imported', -- imported / duplicate / blacklisted
    canonical_video_id TEXT NOT NULL DEFAULT '',
    sampled_sha256     TEXT NOT NULL DEFAULT '',
    size_bytes         INTEGER NOT NULL DEFAULT 0,
    first_seen_at      INTEGER NOT NULL,
    last_seen_at       INTEGER NOT NULL,
    PRIMARY KEY (kind, drive_id, source_id)
);

CREATE INDEX IF NOT EXISTS idx_crawler_seen_sources_drive
    ON crawler_seen_sources(kind, drive_id, status);
CREATE INDEX IF NOT EXISTS idx_crawler_seen_sources_video
    ON crawler_seen_sources(kind, drive_id, status, canonical_video_id);
CREATE INDEX IF NOT EXISTS idx_crawler_seen_canonical
    ON crawler_seen_sources(canonical_video_id, kind, drive_id);

-- 去重事务提交后待清理的本地生成资产。数据库状态先原子落地，文件清理
-- 随后幂等执行；进程中断或文件系统临时失败时由下一轮维护继续处理。
CREATE TABLE IF NOT EXISTS duplicate_asset_cleanup_jobs (
    video_id      TEXT PRIMARY KEY,
    preview_local TEXT NOT NULL DEFAULT '',
    attempts      INTEGER NOT NULL DEFAULT 0,
    last_error    TEXT NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_duplicate_asset_cleanup_jobs_updated
    ON duplicate_asset_cleanup_jobs(updated_at, video_id);

-- Video pairs perceptual matching could not settle. Maintenance replaces the
-- pending rows on every run; dismissed rows record a person's "not a
-- duplicate" decision and keep the pair out of later plans.
CREATE TABLE IF NOT EXISTS duplicate_reviews (
    left_video_id  TEXT NOT NULL,
    right_video_id TEXT NOT NULL,
    status         TEXT NOT NULL CHECK (status IN ('pending', 'dismissed')),
    evidence       TEXT NOT NULL DEFAULT '{}',
    first_seen_at  INTEGER NOT NULL,
    updated_at     INTEGER NOT NULL,
    PRIMARY KEY (left_video_id, right_video_id),
    CHECK (left_video_id < right_video_id)
);
CREATE INDEX IF NOT EXISTS idx_duplicate_reviews_pending
    ON duplicate_reviews(first_seen_at DESC, left_video_id, right_video_id)
    WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_duplicate_reviews_right
    ON duplicate_reviews(right_video_id);

-- 网盘账户
CREATE TABLE IF NOT EXISTS drives (
    id            TEXT PRIMARY KEY,
    kind          TEXT NOT NULL,                -- quark / p115 / p123 / pikpak / wopan / guangyapan / onedrive / googledrive / localstorage / scriptcrawler
    name          TEXT NOT NULL,
    root_id       TEXT NOT NULL DEFAULT '0',
    scan_root_id  TEXT,                          -- deprecated: 扫描起点固定等于 root_id
    credentials   TEXT,                          -- JSON: cookie / refresh_token 等
    status        TEXT DEFAULT 'disconnected',   -- disconnected / ok / error
    last_error    TEXT,
    -- 扫描时要跳过的目录 ID 集合（JSON array of string）。命中其中任意一个的目录及其
    -- 全部子目录都不会被递归扫描，并进入发现快照的策略排除集合 X。
    -- 替代了早期硬编码"影视"目录的特例分支。
    skip_dir_ids  TEXT NOT NULL DEFAULT '[]',
    -- 上一次完成精确策略清理时使用的跳过目录集合；NULL 表示从未执行。
    skip_cleanup_dir_ids TEXT,
    -- 同时生成资源的视频数；0 表示按网盘类型（本地来源只受全局名额限制，云盘一次一个）
    generation_parallelism INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
);

-- 升级前无祖先链记录的补课进度按跳过目录保存。一个永久不可达的目录
-- 不会迫使已经完成的其它跳过目录在每次扫盘时重复遍历。
CREATE TABLE IF NOT EXISTS drive_skip_cleanup_legacy_dirs (
    drive_id     TEXT NOT NULL,
    dir_id       TEXT NOT NULL,
    completed_at INTEGER NOT NULL,
    PRIMARY KEY (drive_id, dir_id)
);

-- 扫描任务状态
CREATE TABLE IF NOT EXISTS scans (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    drive_id    TEXT NOT NULL,
    started_at  INTEGER NOT NULL,
    finished_at INTEGER,
    scanned     INTEGER DEFAULT 0,
    added       INTEGER DEFAULT 0,
    error       TEXT,
    result      TEXT
);

-- Presence-authoritative discovery removes eligible missing files immediately.
-- Incomplete discovery uses this table to require two eligible missing
-- observations; seeing the file clears its counter in either mode.
CREATE TABLE IF NOT EXISTS drive_scan_misses (
    drive_id            TEXT NOT NULL,
    file_id             TEXT NOT NULL,
    consecutive_misses  INTEGER NOT NULL DEFAULT 0,
    last_missing_at     INTEGER NOT NULL,
    PRIMARY KEY (drive_id, file_id)
);

CREATE INDEX IF NOT EXISTS idx_drive_scan_misses_threshold
    ON drive_scan_misses(drive_id, consecutive_misses);

CREATE TRIGGER IF NOT EXISTS cleanup_drive_scan_miss_after_video_delete
AFTER DELETE ON videos
WHEN NOT EXISTS (
    SELECT 1 FROM videos WHERE drive_id = OLD.drive_id AND file_id = OLD.file_id
)
BEGIN
    DELETE FROM drive_scan_misses WHERE drive_id = OLD.drive_id AND file_id = OLD.file_id;
END;

CREATE TRIGGER IF NOT EXISTS cleanup_drive_scan_misses_after_drive_delete
AFTER DELETE ON drives
BEGIN
    DELETE FROM drive_scan_misses WHERE drive_id = OLD.id;
END;

-- 管理后台 session（简单 token 存储）
CREATE TABLE IF NOT EXISTS admin_sessions (
    token      TEXT PRIMARY KEY,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
);

-- 一次性视频分享。token_hash 只保存分享令牌摘要；首次领取时原子写入
-- session_hash，此后只有持有对应 HttpOnly cookie 的浏览器可以继续播放。
CREATE TABLE IF NOT EXISTS video_shares (
    id                 TEXT PRIMARY KEY,
    token_hash         TEXT NOT NULL UNIQUE,
    video_id           TEXT NOT NULL,
    created_at         INTEGER NOT NULL,
    consumed_at        INTEGER NOT NULL DEFAULT 0,
    session_hash       TEXT NOT NULL DEFAULT '',
    session_expires_at INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_video_shares_video
    ON video_shares(video_id);
CREATE INDEX IF NOT EXISTS idx_video_shares_session
    ON video_shares(id, session_hash, session_expires_at);

-- 管理后台登录封禁 IP，服务启动或后台解封时清理
CREATE TABLE IF NOT EXISTS banned_login_ips (
    ip         TEXT PRIMARY KEY,
    reason     TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS login_failures (
    ip              TEXT PRIMARY KEY,
    failure_count   INTEGER NOT NULL,
    first_failed_at INTEGER NOT NULL
);

-- 全局 key-value 设置（preview 开关等）
CREATE TABLE IF NOT EXISTS settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);

-- 普通用户表
CREATE TABLE IF NOT EXISTS users (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    username   TEXT NOT NULL UNIQUE COLLATE NOCASE,
    password   TEXT NOT NULL,                    -- bcrypt 哈希
    role       TEXT NOT NULL DEFAULT 'user',     -- admin / user
    banned     INTEGER NOT NULL DEFAULT 0,       -- 1 = 被封禁
    created_at INTEGER NOT NULL
);

-- 短视频 feed 会话快照：token → 压缩二进制 SFB1 或有序 ID JSON。
-- owner_user_id 与 mode 为辅助索引列，供按账号/模式批量作废会话使用；
-- 读取时仍以 video_ids 载荷内编码的 mode 为权威来源。
-- 持久化让后端重启/更新不再使旧 token 失效，前端可从上次游标续播同一轮。
-- 过期与数量上限由 API 层在写入时清理。
CREATE TABLE IF NOT EXISTS shorts_feed_sessions (
    token         TEXT PRIMARY KEY,
    video_ids     TEXT NOT NULL,
    owner_user_id INTEGER NOT NULL DEFAULT 0,
    mode          TEXT NOT NULL DEFAULT '',
    last_access   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_shorts_feed_sessions_last_access
    ON shorts_feed_sessions(last_access);

-- Private Telegram integration configuration, omitted from exported backups.
CREATE TABLE IF NOT EXISTS telegram_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    config TEXT NOT NULL,
    bot_token TEXT NOT NULL DEFAULT '',
    api_id INTEGER NOT NULL DEFAULT 0,
    api_hash TEXT NOT NULL DEFAULT '',
    version TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS crawler_upload_results (
  drive_id TEXT PRIMARY KEY,
  result TEXT NOT NULL
);

-- Discovery aliases are typed and scoped; failures never enter this table.
CREATE TABLE IF NOT EXISTS crawler_discoveries (
    drive_id TEXT NOT NULL,
    discovery_key TEXT NOT NULL,
    source_id TEXT NOT NULL,
    PRIMARY KEY (drive_id, discovery_key)
);
CREATE TABLE IF NOT EXISTS crawler_tasks (
    task_id TEXT PRIMARY KEY,
    drive_id TEXT NOT NULL,
    state TEXT NOT NULL,
    accepted_at INTEGER NOT NULL,
    result TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_crawler_tasks_drive ON crawler_tasks(drive_id, accepted_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_crawler_tasks_active ON crawler_tasks(drive_id)
    WHERE state IN ('queued', 'running');
CREATE TABLE IF NOT EXISTS crawler_upload_tasks (
    task_id TEXT PRIMARY KEY,
    drive_id TEXT NOT NULL,
    parent_task_id TEXT NOT NULL DEFAULT '',
    result TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_crawler_upload_parent ON crawler_upload_tasks(parent_task_id);
CREATE INDEX IF NOT EXISTS idx_crawler_upload_drive ON crawler_upload_tasks(drive_id);
