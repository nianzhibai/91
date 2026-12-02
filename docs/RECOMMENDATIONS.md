# 推荐、账号互动与短视频遥测

本系统为私人片库提供两套共享纯算法内核（[`internal/recommend`](../backend/internal/recommend/)）的推荐流水线：视频详情页相关推荐与短视频（Shorts）混合个性化推荐，并配套账号级三态互动与本部署观看遥测。

## 整体架构

```mermaid
flowchart LR
    U[已登录用户] -->|PUT /api/video/:id/reaction| R[(user_video_reactions)]
    U -->|POST /api/shorts/events<br/>source: shorts / detail| E[(user_video_events)]
    E --> SN[(user_video_seen<br/>账号本轮已看)]
    R -->|like 同步标记| SN
    R --> P[正向兴趣画像 + 单条点踩屏蔽<br/>recommendCache 5m TTL + CAS]
    E --> P
    C[(SQLite 索引召回<br/>标签 / 作者 / 兄弟目录 / 热门最新)] --> S[纯内存打分与重排<br/>internal/recommend]
    P --> S
    SN -. NOT EXISTS .-> C
    SN -. NOT EXISTS .-> F
    SN -. NOT EXISTS .-> RND[GET /api/shorts/next?mode=random]
    R --> LIK[GET /api/shorts/next?mode=liked]
    S --> D[GET /api/video/:id/recommendations]
    S --> F[GET /api/shorts/next?mode=recommend]
```

## 详情页相关推荐

`GET /api/video/{id}/recommendations` 取代旧的“最新 48 条截断”，采用多通道索引召回 + 综合打分重排：

- **召回通道**：
  1. **标签召回**（`RecallRecommendationsByTags`）：按全库 IDF 稀有度排序；当库规模 ≥ 200 且存在窄标签时自动跳过覆盖率 > 40% 的极宽泛标签。单个标签命中 ≤ 2,000 条时通过有界最小堆（最新）+ Algorithm R 水塘抽样（老片）全量扫描；超过 2,000 条的宽泛标签自动切换为 `idx_video_tags_tag` 上的 O(1) 尾窗 + 随机 `rowid` 枢轴窗口抽样。
  2. **同作者召回**（`RecallRecommendationsByAuthor`）：走部分索引 `idx_videos_canonical_author`，取最新 + 随机 `rowid` 抽样。
  3. **兄弟目录召回**（`RecallRecommendationsBySiblingDirectory`）：走覆盖部分索引 `idx_videos_canonical_drive_dirpath`，从当前目录向前后双向 skip-scan 相邻目录（如相邻季），跳过同父目录（已由合集栏展示）。
  4. **全库随机探索**（`RecallRecommendationsRandom`）：按 `rowid` 多窗口随机枢轴抽样，保证老片可达。
- **综合打分与重排**：
  - 内容相关度 = `0.55 × TagIDF余弦` + `0.25 × 同作者` + `0.12 × 兄弟/同顶层目录亲缘` + `0.08 × 系列前缀`，叠加 Beta(2,2) 赞踩平滑质量分、60 天半衰期新鲜度与微量随机扰动。
  - 缩略图就绪视频严格优先于未就绪视频；同父目录视频仅在跨目录候选不足时兜底；保留探索配额、应用作者/目录多样性软上限，并在输出前做相邻打散。

## 短视频栏目、混合推荐与本轮已看去重

`GET /api/shorts/next` 支持五种模式：`recommend`（默认，个性化混合推荐）、`random`（纯全库未看均匀随机）、`liked`（当前账号点赞列表，按最近点赞时间倒序）、`latest`（最新 100 条）与 `hot`（全库获赞视频，向后兼容保留）。

- **正向兴趣画像（Positive-Only）**：
  - 仅由正向信号累加标签 / 作者 / 目录权重：点赞 `5.0`；短视频（`source="shorts"`）完播 `3.0`（循环每次额外 `+1.5`，封顶 3 次）、部分观看 `1.0`；详情页（`source="detail"`）完播 `2.0`（不叠加循环加成）、部分观看 `1.0`。全部权重按 30 天半衰期时间衰减，最近 10 条正向**短视频**观看事件享有 `1.6×` 短期加权（详情页事件不占用也不享受该短期加权）。
  - **快滑（`skip`）与点踩（`dislike`）永不扣减标签/作者/目录分**：`skip` 仅标记本轮已看 `user_video_seen`，不进入兴趣画像也不占用画像的 1,000 条正向观看事件加载预算；`dislike` 写入单条硬屏蔽集 `DislikedIDs`，避免在私人片库中误伤整类主题。
  - 点赞信号按最近 500 条加载；点踩屏蔽独立全量加载（不与点赞共用 500 条上限），确保早期点踩不会随点赞增多而失效。
- **账号级本轮已看集合（`user_video_seen`）与自动轮次重置**：
  - `user_video_seen(user_id, video_id, seen_at)` 独立于会滚动裁剪的 `user_video_events`，按账号持久保存当前轮次内已看过的视频，跨会话、跨重启、跨设备同步，由 `recommend` 与 `random` 共享。
  - **写入来源**：`POST /api/shorts/events`（支持 `source: "shorts" | "detail"`，默认 `"shorts"`）在写入 `user_video_events` 的同一事务内同步写入 `user_video_seen`；`PUT /api/video/{id}/reaction` 或 `POST /api/video/{id}/like` 将视频置为 `like` 时同步标记本轮已看。升级后首次启动会通过 `settings.user_video_seen_backfilled` 一次性回填历史已看与已赞记录。
  - **SQL 级 `NOT EXISTS` 过滤**：`recommend` 的全部召回通道（标签、作者、热门/最新、SFB1 探索）与 `random` 的 SFB1 快照构建及翻页查询均通过主键索引 `NOT EXISTS` 过滤 `user_video_seen` 与 `dislike`，大比例已看下不会出现召回空仓，也不会拼接大 `NOT IN`；热门通道额外过滤当前用户自己已赞过的视频，防止新一轮开头被已赞片霸屏。同目录系列续播仍加载完整目录以保证 `IsSeries` 识别准确，再按 `user_video_seen` 过滤已看集数。
  - **无写锁常规读与自动开启新一轮**：新建 `recommend`/`random` 快照时先在事务外并发 WAL 读未看集合（两者均排除传入的 `after` 锚点，避免末条正在播放且事件尚未上报时产生单条微型轮次）；仅当未看数为 0 时才获取写事务并在事务内二次确认，若全库仍存在未点踩可见视频则原子清空该用户的 `user_video_seen`（保留 `user_video_events` 兴趣画像和 `DislikedIDs`），并按 `shorts_feed_sessions.mode` 同步作废该账号其他活跃的 `recommend`/`random` 会话，将上一轮最后看过的最多 30 条（不超过总数的 1/3，含 `after` 锚点）后置到新一轮 SFB1 尾部并挂入 `SoftCooldown`，在响应中返回 `cycleReset: true`。期间新扫描入库的视频天然不在 `user_video_seen` 中，会优先被刷到而不会误触发重置。
  - **进度查询与手动重置**：提供 `GET /api/shorts/seen/stats`（返回 `{seen, eligible, remaining}`）和 `POST /api/shorts/seen/reset`（清空本轮 `user_video_seen` 并按 `mode` 作废该账号的 `recommend`/`random` 活跃快照，不影响 `liked` 会话与兴趣画像）。
- **我的喜欢（`mode=liked`）与会话归属隔离**：
  - `mode=liked` 走部分索引 `idx_user_video_reactions_user_reaction_time` 按 `updated_at DESC` 生成快照，不受 `user_video_seen` 过滤，翻页时实时跳过已取消点赞或隐藏的视频。
  - `shorts_feed_sessions` 通过 `owner_user_id` 与 `mode` 列记录归属与模式，`liked`/`random`/`recommend` 的 `feedToken` 跨账号复用会返回 `410 Gone`。
- **目录画像与系列续播**：
  - 传入 `after=<videoId>` 时，对锚点所在目录统计主标签对已打标视频的覆盖率（`maxCount / taggedVideos ≥ 0.40` 视为语义主题目录，无标签目录默认视为语义目录）。
  - 语义目录下若至少 3 个视频共享去除数字/分隔符后的文件名词干，按自然排序（[`internal/natural`](../backend/internal/natural/)）优先续播后续集数并锁定前缀连续；同目录占比硬上限 `max(1, Limit×2/5)`，探索槽保底 `max(1, Limit/5)`。
- **会话与缓存**：
  - 个性化会话状态与 SFB1 快照共存在 `shortsFeeds`（`feedSessionStore`）同一条目内，按 `userID` 隔离并共享 24 小时 TTL 与 64 会话 LRU 淘汰。冷启动批次已下发的视频也会记录进 `servedSet`，中途点赞切入个性化时不会立刻重复推出；内存 `servedSet` 同时兜底前端预取队列中尚未上报 `seen` 的时间差。
  - 推荐专用缓存（`recommendCache`）独立于公开 `/api/tags` 缓存，包含原子 `tagStats`（30s TTL）、`dirProfiles`（10m TTL）与 `userProfiles`（5m TTL）。观看事件与增量互动在**写库前**先采样缓存条目版本号，写库后对热缓存执行版本号 CAS 增量更新、对冷缓存或版本号已变化的条目直接失效重建，防止并发重建与增量更新重复计入。
- **观看事件遥测（`POST /api/shorts/events`）**：
  - 单次最多上报 32 条 `{videoId, source?, kind, watchMs, durationMs?, loopCount?}`，`source` 支持 `shorts`（默认）或 `detail`，`kind` 为 `complete` / `partial` / `skip`；未知或已隐藏视频会被静默跳过且不污染内存缓存与 `user_video_seen`。
  - SDK 提供框架无关收集器 [`createShortsTelemetry`](../sdk/src/shorts/telemetry.ts)（仅统计真实播放时长、未出帧不误记 `skip`、播放达 80% 尾段回绕才计 `loop`、支持批量/定时/`pagehide` `keepalive` 上报）。
  - 数据表 `user_video_events` 按 90 天滚动保留且单用户封顶 10,000 行，通过 `(user_id, created_at DESC, id DESC)` 索引边界裁剪。

## 账号级互动与升级迁移

- **表结构**：`user_video_reactions(user_id, video_id, reaction, created_at, updated_at)` 以登录账号为主键维度，替代旧的匿名 `video_reaction_visits`。
- **单用户升级迁移**：升级后首次启动且库内仅 1 个账号、尚未写入 `user_video_reactions` 时，自动把历史 `video_reaction_visits` 中每条视频最新非 `none` 互动归属给该唯一账号（通过 `settings.user_video_reactions_migrated` 保证仅执行一次）；多用户部署保留聚合计数不变，不猜测归属。
- **生命周期一致性**：
  - 删除用户（`DeleteUser`）：同一事务内按该用户的活跃互动回退 `videos.likes` / `videos.dislikes` 与 `last_liked_at`，并清理 `admin_sessions`、`user_video_reactions`、`user_video_events`、`user_video_seen` 与归属的 `shorts_feed_sessions`，同时失效其内存画像缓存与活跃 Shorts 会话。
  - 删除视频 / 去重合并：详见 [去重体系](DEDUP.md)。
  - 备份与恢复：`user_video_reactions` 与 `user_video_seen` 均归属 `videoRows` 且随 `UserInfo` 选项一同备份，恢复时按 `username COLLATE NOCASE` 重映射到目标库 `user_id`；`user_video_events` 归属 `localRows`（本部署遥测日志），不进入备份归档，也不在恢复时覆盖。

## 契约变更与废弃项

| 接口 / 字段 | 变化说明 |
| --- | --- |
| `PUT /api/video/{id}/reaction` | 改为按登录账号持久化；请求体 `visitId` 变为可选并标记 **deprecated**（兼容旧前端传入但服务端忽略） |
| `POST /api/video/{id}/like` | 标记 **deprecated**（推荐改用 `PUT /api/video/{id}/reaction`）；**破坏性行为变更**：不再每次调用累加 `likes`，改为对当前账号幂等置为 `like` |
| `DELETE /api/video/{id}/like` | 标记 **deprecated**；改为仅清除当前账号的 `like`，不会减扣他人点赞，也不会误删当前账号的 `dislike` 屏蔽 |
| `GET /api/video/{id}` | 新增可选字段 `reaction`（当前账号的 `like` / `dislike`） |
| `GET /api/shorts/next` | 支持 `mode=recommend\|random\|liked\|latest\|hot` 与可选 `after`；新增可选响应字段 `cycleReset`（自动开启新一轮时为 `true`）；登录态自动返回账号级 `reaction`；查询参数 `visitId` 标记 **deprecated** 并忽略 |
| `POST /api/shorts/events` | 新增批量播放观看事件上报接口，支持可选 `source`（`shorts` / `detail`），并同步写入本轮已看 `user_video_seen` |
| `GET /api/shorts/seen/stats` | 新增账号级本轮已看进度查询接口，返回 `{seen, eligible, remaining}` |
| `POST /api/shorts/seen/reset` | 新增手动重置本轮已看接口，清空 `user_video_seen` 并作废 `recommend`/`random` 活跃快照 |
