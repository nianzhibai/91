# 配置 Telegram

原生和 Docker 部署均在网站后台配置，无需额外部署 Bot API 服务。从使用 Bot API 服务的旧版本升级时，Telegram 会先自动关闭，补填 API ID / API Hash 后重新启用，见 [旧部署升级](../backend/README.md#telegram-bot-api-部署)。

## 启用 Telegram

1. 向 `@BotFather` 发送 `/newbot`，创建机器人并取得 **Bot Token**。
2. 在 `my.telegram.org` 的 API development tools 获取 **API ID / API Hash**。
3. 打开「配置面板 → Telegram」，填写这三项凭据。需要代理时，在「连接设置」填写网站进程可访问的 HTTP/HTTPS 或 SOCKS5/SOCKS5H 地址；留空直连。
4. 启用并保存，在后台 Telegram 页面点击「测试连接」。
5. 私聊机器人发送 `/id`，将回复的数字填入「允许的用户 ID」并保存。名单为空时不接收视频。
6. 向机器人发送或转发视频，检查接收结果。选填「站点地址」后，机器人回复会附带视频链接。

也可修改 `config.yaml` 中的 `telegram` 配置，保留其他已有配置项：

```yaml
telegram:
  enabled: true
  api_id: 12345
  api_hash: "填写 32 位 API Hash"
  bot_token: "填写 BotFather 提供的 Token"
  allowed_user_ids: [123456789]
  connection_proxy: ""
  site_base_url: "https://video.example.com"
  storage_directory: ""
```

配置保存后自动应用；修改凭据、连接代理或存储目录会自动重连。Docker 中的 `127.0.0.1` 指网站容器自身，代理地址需从容器内可访问。

## 私聊机器人

| 命令 | 用途 |
| --- | --- |
| `/start` | 打开首页，进入个人任务、统计或帮助。配置站点地址后可直接打开网站 |
| `/help` | 查看当前可用的保存方式和标题示例 |
| `/id` | 查看自己的 Telegram ID，未开通权限时也可使用 |
| `/dl 链接 自定义标题` | 保存外部视频，标题可省略。启用外链解析后出现在菜单中 |
| `/tasks` | 分页查看自己通过当前机器人提交、仍保留来源信息的任务，可刷新、取消或重试 |
| `/status` | 查看全站所有 Telegram 用户的入库统计。今日数据按网站定时任务时区计算，后续网盘转存另行统计 |

可以直接发送或转发视频，视频说明优先用作标题。Telegram 消息链接请单独发送，机器人会读取有权访问的原消息及同一媒体组中的视频。外部链接支持分享文案，每条消息只处理第一个外链。

机器人在原回复中更新进度。等待自动重试时无需重发。收到最终失败通知后，请根据原因处理，再点「重新尝试」。媒体组处理结束后可逐项查看详情，或选择「重试失败项」。转发同一视频可能共用下载任务，只有原提交者可以操作。任务来源信息过期后，需重新发送原视频或链接。

## 修改存储目录

「配置面板 → Telegram → 下载设置 → 视频与会话目录」对应 `telegram.storage_directory`。填写新目录的绝对路径，例如 `/mnt/telegram`，并确保网站进程有读写权限。留空时使用 `storage.data_dir` 下的 `telegram/`；相对路径按网站进程的工作目录解析。

该目录包含 `library/`（视频）和 `sessions/`（机器人会话）。仅修改配置不会自动迁移文件；已有数据时按以下顺序操作：

1. 停止网站服务，避免下载或转存期间移动文件。
2. 将旧目录的全部内容复制到新目录，保留子目录结构和文件权限，包括 `library/`、`sessions/`。
3. 修改 `config.yaml` 中的 `telegram.storage_directory` 为新目录的绝对路径。一键安装的配置文件默认为 `/opt/91/config.yaml`，源码部署为 `backend/config.yaml`。
4. 启动网站，测试连接，确认旧视频可播放、新视频写入新目录后，再清理旧目录。

尚无旧数据时，可直接在配置面板修改并保存。`sessions/` 包含会话密钥，不要公开或供多个实例同时使用。

### Docker 目录挂载

配置面板填写的是**容器内路径**。例如将宿主机 `/mnt/telegram` 挂载到容器 `/telegram`，在原 Compose 服务中保留现有数据挂载并追加：

```yaml
services:
  "91":
    volumes:
      - ./data:/opt/91/data
      - /mnt/telegram:/telegram
```

将 `telegram.storage_directory` 设为 `/telegram`，运行 `docker compose up -d 91` 应用挂载。已有数据时，先停止容器、将旧目录内容复制到宿主机 `/mnt/telegram/`，再修改配置并启动；默认部署的配置文件位于宿主机 `./data/config.yaml`，旧存储目录为 `./data/telegram/`。

## 外部视频链接解析（yt-dlp）

启用 `ytdlp.enabled` 后，向机器人直接发送外部视频链接（支持 YouTube、X / Twitter、Pornhub、Bilibili 等 `yt-dlp` 支持的站点，也兼容手机端分享的混排文案和 `fxtwitter`/`vxtwitter` 链接，或使用 `/dl 链接 自定义标题`），后台会异步执行「元数据解析 → 去重/风控预检 → 下载封装 → 入库」，实时编辑 Telegram 进度消息，并默认存入 `telegram-local`（自动打 `TG` 标签，参与夜间云盘转存）。

```yaml
ytdlp:
  enabled: true
  binary_path: "yt-dlp"
  js_runtime_path: ""
  proxy: ""
  cookies_dir: ""
  max_height: 1080
  format: ""
  max_file_size_bytes: 4294967296
  max_duration: 14400
  max_playlist_items: 10
  timeout_seconds: 1800
  concurrency: 1
  use_source_thumbnail: true
  impersonate: ""
```

配置与运行要点：

- **Docker 与原生依赖**：Docker 镜像已内置官方独立版 `yt-dlp`（含 `yt-dlp-ejs` 与 `curl_cffi`）和 `deno`（YouTube EJS 所需 JS 运行时）。原生一键安装（`install.sh`）在在线安装时默认自动安装 `yt-dlp` 与 `deno`（离线 `--package` 或设置 `INSTALL_YTDLP=0` 时跳过）。
- **独立检查与一键更新 `yt-dlp`**：支持调用 `GET /admin/api/ytdlp/update/check` 检查官方最新 Release，并通过 `POST /admin/api/ytdlp/update` 经 SHA-256 校验与 `--version` 自检后原子更新到 `storage.data_dir/tools/yt-dlp`（免重启 91、Docker 卷持久化生效）；当 `ytdlp.binary_path` 保持默认命令名 `yt-dlp` 时，会自动在托管路径与系统路径之间选用版本较新的二进制。
- **按域名隔离 Cookies**：YouTube 机房 IP 风控、X 敏感推文、Bilibili 高码率或抖音链接需要登录态时，可通过管理接口 `PUT /admin/api/ytdlp/cookies/{domain}` 上传 Netscape 格式 `cookies.txt`，或直接放到 `storage.data_dir/ytdlp/cookies/<domain>.txt`（例如 `youtube.com.txt`、`x.com.txt`、`pornhub.com.txt`、`bilibili.com.txt`、`default.txt`），子域名自动按主域名匹配。Cookies 仅保存于宿主机本地，不会进入便携备份。
- **独立代理**：`ytdlp.proxy` 与 `telegram.connection_proxy` 互不影响，可按目标站点出口需求单独配置。
- **多视频与防误拉合集**：YouTube 单视频链接即使带有 `list=` 参数也默认只保存当前视频；X 单条多视频推文或小合集在不超过 `max_playlist_items` 时自动展开为多任务进度卡片并存入同一分组目录。
