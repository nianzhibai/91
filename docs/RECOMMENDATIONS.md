# 推荐、账号互动与短视频遥测

本系统为私人片库提供两套共享纯算法内核（[`internal/recommend`](../backend/internal/recommend/)）的推荐流水线：视频详情页相关推荐与短视频（Shorts）混合个性化推荐，并配套账号级三态互动与本部署观看遥测。

## 整体架构

```mermaid
flowchart LR
    U[已登录用户] -->|PUT /api/video/:id/reaction| R[(user_video_reactions)]
    U -->|POST /api/shorts/events| E[(user_video_events)]
    R --> P[正向兴趣画像 + 单条点踩屏蔽<br/>recommendCache 5m TTL + CAS]
    E --> P
    C[(SQLite 索引召回<br/>标签 / 作者 / 兄弟目录 / 全库抽样)] --> S[纯内存打分与重排<br/>internal/recommend]
    P --> S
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

## 短视频混合推荐与遥测

`GET /api/shorts/next?mode=recommend` 以全库洗牌后的二进制 `rowid` 快照（SFB1）为探索主干，在存在用户正向信号、点踩屏蔽、`after` 锚点或活跃个性化会话时切入混合推荐：

- **正向兴趣画像（Positive-Only）**：
  - 仅由正向信号累加标签 / 作者 / 目录权重：点赞 `5.0`、完播 `3.0`（循环每次额外 `+1.5`，封顶 3 次）、部分观看 `1.0`；按 30 天半衰期时间衰减，最近 10 条正向观看事件享有 `1.6×` 短期加权。
  - **快滑（`skip`）与点踩（`dislike`）永不扣减标签/作者/目录分**：`skip` 仅写入 7 天冷却集 `RecentWatched`；`dislike` 仅写入单条硬屏蔽集 `DislikedIDs`，避免在私人片库中误伤整类主题。
  - 点赞信号按最近 500 条加载；点踩屏蔽独立全量加载（不与点赞共用 500 条上限），确保早期点踩不会随点赞增多而失效。
- **目录画像与系列续播**：
  - 传入 `after=<videoId>` 时，对锚点所在目录统计主标签对已打标视频的覆盖率（`maxCount / taggedVideos ≥ 0.40` 视为语义主题目录，无标签目录默认视为语义目录）。
  - 语义目录下若至少 3 个视频共享去除数字/分隔符后的文件名词干，按自然排序（[`internal/natural`](../backend/internal/natural/)）优先续播后续集数并锁定前缀连续；同目录占比硬上限 `max(1, Limit×2/5)`，探索槽保底 `max(1, Limit/5)`。
- **会话与缓存**：
  - 个性化会话状态与 SFB1 快照共存在 `shortsFeeds`（`feedSessionStore`）同一条目内，按 `userID` 隔离并共享 24 小时 TTL 与 64 会话 LRU 淘汰。冷启动批次已下发的视频也会记录进 `servedSet`，中途点赞切入个性化时不会立刻重复推出。
  - 推荐专用缓存（`recommendCache`）独立于公开 `/api/tags` 缓存，包含原子 `tagStats`（30s TTL）、`dirProfiles`（10m TTL）与 `userProfiles`（5m TTL）。观看事件与增量互动在**写库前**先采样缓存条目版本号，写库后对热缓存执行版本号 CAS 增量更新、对冷缓存或版本号已变化的条目直接失效重建，防止并发重建与增量更新重复计入。
  - 全部召回通道（标签、作者、兄弟目录、热门/最新、随机探索）均在 Go 侧流式过滤排除集（`servedSet` + 全量 `DislikedIDs`），SQL 查询不再拼接无上限的 `NOT IN` 参数列表。
- **观看事件遥测（`POST /api/shorts/events`）**：
  - 单次最多上报 32 条 `{videoId, kind, watchMs, durationMs?, loopCount?}`，`kind` 为 `complete` / `partial` / `skip`；未知或已隐藏视频会被静默跳过且不污染内存缓存。
  - SDK 提供框架无关收集器 [`createShortsTelemetry`](../sdk/src/shorts/telemetry.ts)（仅统计真实播放时长、未出帧不误记 `skip`、播放达 80% 尾段回绕才计 `loop`、支持批量/定时/`pagehide` `keepalive` 上报）。
  - 数据表 `user_video_events` 按 90 天滚动保留且单用户封顶 10,000 行，通过 `(user_id, created_at DESC, id DESC)` 索引边界裁剪。

## 账号级互动与升级迁移

- **表结构**：`user_video_reactions(user_id, video_id, reaction, created_at, updated_at)` 以登录账号为主键维度，替代旧的匿名 `video_reaction_visits`。
- **单用户升级迁移**：升级后首次启动且库内仅 1 个账号、尚未写入 `user_video_reactions` 时，自动把历史 `video_reaction_visits` 中每条视频最新非 `none` 互动归属给该唯一账号（通过 `settings.user_video_reactions_migrated` 保证仅执行一次）；多用户部署保留聚合计数不变，不猜测归属。
- **生命周期一致性**：
  - 删除用户（`DeleteUser`）：同一事务内按该用户的活跃互动回退 `videos.likes` / `videos.dislikes` 与 `last_liked_at`，并清理 `admin_sessions`、`user_video_reactions`、`user_video_events`，同时失效其内存画像缓存。
  - 删除视频 / 去重合并：详见 [去重体系](DEDUP.md)。
  - 备份与恢复：`user_video_reactions` 归属 `videoRows` 且随 `UserInfo` 选项一同备份，恢复时按 `username COLLATE NOCASE` 重映射到目标库 `user_id`；`user_video_events` 归属 `localRows`（本部署遥测日志），不进入备份归档，也不在恢复时覆盖。

## 契约变更与废弃项

| 接口 / 字段 | 变化说明 |
| --- | --- |
| `PUT /api/video/{id}/reaction` | 改为按登录账号持久化；请求体 `visitId` 变为可选并标记 **deprecated**（兼容旧前端传入但服务端忽略） |
| `POST /api/video/{id}/like` | 标记 **deprecated**（推荐改用 `PUT /api/video/{id}/reaction`）；**破坏性行为变更**：不再每次调用累加 `likes`，改为对当前账号幂等置为 `like` |
| `DELETE /api/video/{id}/like` | 标记 **deprecated**；改为仅清除当前账号的 `like`，不会减扣他人点赞，也不会误删当前账号的 `dislike` 屏蔽 |
| `GET /api/video/{id}` | 新增可选字段 `reaction`（当前账号的 `like` / `dislike`） |
| `GET /api/shorts/next` | 新增可选查询参数 `after`；登录态自动返回账号级 `reaction`；查询参数 `visitId` 标记 **deprecated** 并忽略 |
| `POST /api/shorts/events` | 新增批量短视频观看事件上报接口 |
