<p align="center">
  <img width="120" height="120" alt="91" src="https://github.com/user-attachments/assets/5b323c94-bbd3-4dce-bbc8-adc86935b7de" />
</p>

<h1 align="center">91</h1>

<p align="center">
  你的私有视频站 — 聚合多网盘、本地存储与 Telegram，浏览器即点即播
</p>

<p align="center">
  <a href="#功能特性">功能特性</a> ·
  <a href="#界面预览">界面预览</a> ·
  <a href="#快速开始">快速开始</a> ·
  <a href="#文档">文档</a> ·
  <a href="#捐赠">捐赠</a>
</p>

## 功能特性

- **多源片库** — 支持 115、夸克、PikPak、123、联通、移动、光鸭、OneDrive、Google Drive、WebDAV、本地存储及站内上传/直链下载，见 [凭证指南](docs/DRIVE_CREDENTIALS.md)
- **低带宽播放** — 支持主流网盘原画 302 直链与云端兼容播放，降低服务器带宽占用，见 [播放链路](docs/CLOUD_PLAYBACK.md)
- **短视频与推荐** — 抖音风格刷片模式，支持个性化推荐、点赞屏蔽与本轮已看去重，见 [推荐机制](docs/RECOMMENDATIONS.md)
- **整理与去重** — 定时扫盘清理、自动生成封面与预览（支持 GPU 加速）及多层智能去重，见 [去重体系](docs/DEDUP.md)
- **接入 Telegram** — 后台直连机器人接收视频并转存云盘，内置 `yt-dlp` 解析外部视频链接，见 [配置指南](docs/TELEGRAM.md)
- **爬虫脚本** — 支持导入自定义 Python 爬虫脚本，协议见 [crawler.v3](docs/CRAWLER_PROTOCOL.md)
- **分享与三屏** — 支持"看完即焚"一次性分享链接，桌面端竖屏支持三屏对比画面
- **多前端与备份** — 内置两套官方前端可一键切换，支持 [自定义前端](docs/CUSTOM_FRONTEND.md) 与在线备份迁移

## 界面预览

<table>
  <tr>
    <td width="50%"><img src="ReadMeImage/home.webp" alt="首页" width="100%" /></td>
    <td width="50%"><img src="ReadMeImage/player.webp" alt="视频播放页" width="100%" /></td>
  </tr>
  <tr>
    <td align="center">首页</td>
    <td align="center">视频播放页</td>
  </tr>
  <tr>
    <td colspan="2"><img src="ReadMeImage/admin.webp" alt="管理后台" width="100%" /></td>
  </tr>
  <tr>
    <td colspan="2" align="center">管理后台</td>
  </tr>
</table>

## 快速开始

支持 Linux `amd64` / `arm64`，部署完成后访问 `http://<服务器IP>:9191/`，按页面引导创建管理员账号。

### 一键安装脚本（推荐）

```bash
sudo apt update && sudo apt install -y curl ca-certificates
curl -fsSL https://raw.githubusercontent.com/nianzhibai/91/main/install.sh -o install.sh
sudo bash install.sh
```

常用管理命令（更多见 `91 --help`）：

```bash
91                  # 打开管理菜单
91 start            # 启动（同样支持 stop / restart / status / logs）
91 update           # 更新到最新版本
91 frontend status  # 管理前端版本
91 reset-password   # 重置密码
91 uninstall        # 卸载
```

### Docker 部署

```bash
mkdir -p 91 && cd 91
curl -fsSL https://raw.githubusercontent.com/nianzhibai/91/main/91-docker.sh -o 91-docker.sh
bash 91-docker.sh install
```

常用管理命令：

```bash
bash 91-docker.sh update           # 更新镜像并重建容器
bash 91-docker.sh gpu              # 配置 GPU 硬件加速
bash 91-docker.sh frontend status  # 管理前端版本
bash 91-docker.sh reset-password   # 重置密码
bash 91-docker.sh uninstall        # 卸载
docker compose logs -f             # 查看日志
```

## 数据默认位置

| 类型 | 一键安装 | Docker Compose |
| --- | --- | --- |
| 配置文件 | `/opt/91/config.yaml` | `<部署目录>/data/config.yaml` |
| 数据库 | `/opt/91/data/91.db` | `<部署目录>/data/91.db` |
| Telegram 视频 | `/opt/91/data/telegram/library/` | `<部署目录>/data/telegram/library/` |
| 数据目录 | `/opt/91/data/` | `<部署目录>/data/` |

目录迁移、GPU 加速、源码部署与旧部署升级见 [后端文档](backend/README.md)。

## 特色说明

### 一次性分享

> 链接首次成功领取后即失效，领取者无需登录即可播放该视频

<img src="ReadMeImage/share.webp" alt="一次性分享" width="100%" />

### 三屏画面

> 仅支持桌面端竖屏视频（通过服务器中转播放）

<table>
  <tr>
    <td width="50%"><img src="ReadMeImage/single-screen.webp" alt="单屏画面" width="100%" /></td>
    <td width="50%"><img src="ReadMeImage/triple-screen.webp" alt="三屏画面" width="100%" /></td>
  </tr>
  <tr>
    <td align="center">单屏画面</td>
    <td align="center">三屏画面</td>
  </tr>
</table>

## 文档

- [文档索引](docs/README.md) — 完整指南、扩展协议与运行机制
- [后端文档](backend/README.md) — 本地开发、源码部署、旧部署升级与 GPU 加速
- [网盘凭证](docs/DRIVE_CREDENTIALS.md) · [Telegram 与 yt-dlp](docs/TELEGRAM.md) · [在线播放链路](docs/CLOUD_PLAYBACK.md)
- [前端版本与发布](docs/FRONTEND_RELEASES.md) · [自定义前端](docs/CUSTOM_FRONTEND.md) · [爬虫协议](docs/CRAWLER_PROTOCOL.md)

## 使用须知

- **本项目仅面向个人私有部署，请遵守法律法规**
- 基于 [MIT License](LICENSE) 开源

## 致谢

- [Cli-Proxy-API-Management-Center](https://github.com/router-for-me/Cli-Proxy-API-Management-Center) — 参考页面设计
- [ArtPlayer](https://github.com/zhw2590582/ArtPlayer) — 播放器
- [td](https://github.com/gotd/td) — Telegram 客户端库
- [OpenList](https://github.com/OpenListTeam/OpenList) — 参考部分网盘接口
- [yt-dlp](https://github.com/yt-dlp/yt-dlp) — 外链视频解析

## 捐赠

如果你喜欢这个项目，欢迎 [支持](https://91-sponsors.nianzhibai.workers.dev/)，感谢你的支持

<p>
  <a href="https://91-sponsors.nianzhibai.workers.dev/">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://91-sponsors.nianzhibai.workers.dev/badge-dark.svg" />
      <img alt="捐赠记录" src="https://91-sponsors.nianzhibai.workers.dev/badge.svg" />
    </picture>
  </a>
</p>
