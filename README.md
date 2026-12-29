# GitHub Backup

[![CI](https://github.com/AaronL725/GitHub-Backup/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/AaronL725/GitHub-Backup/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/AaronL725/GitHub-Backup?label=release)](https://github.com/AaronL725/GitHub-Backup/releases/latest)
[![Go](https://img.shields.io/github/go-mod/go-version/AaronL725/GitHub-Backup)](go.mod)

在自己的 Linux 主机上备份个人 GitHub 账号。另一账号的**私有镜像**随时可供克隆，**Google Drive 恢复点**保留历史代码、讨论和 Release 附件。

[备份范围](#备份范围) · [首次部署](#首次部署) · [检查备份](#检查备份) · [恢复数据](#恢复数据) · [运行维护](#运行维护)

## 备份范围

如果源仓库暂时无法访问，可以直接克隆私有镜像。如果误删了分支，删除操作可能已同步到镜像。这时要从 Drive 选择删除前的 Git 恢复点。

```mermaid
flowchart LR
    source["GitHub 源账号"] -->|Git · REST · GraphQL| worker["ghbackup"]
    worker -->|分支 · 标签 · LFS| mirror["GitHub 私有镜像"]
    worker -->|Git 和元数据恢复点| drive["Google Drive"]
    drive -->|按清单读回并校验| restore["本地恢复目录"]
```

| 数据 | 私有镜像 | Google Drive |
| --- | --- | --- |
| Git | 分支、标签、提交历史、默认分支和 LFS 对象 | 裸仓库、LFS 对象、Git notes、可读取的 PR 引用和 Wiki 历史 |
| 源码 | 克隆后检出所需分支 | 工作盘空间充足时，额外展开默认分支供直接浏览 |
| 协作记录 | 仅同步 Git 数据 | Issues、标签、里程碑、PR、评审、评论、Discussions 及可下载的 GitHub 附件 |
| Releases | Git 标签 | 发布记录、附件原名、二进制文件和校验清单 |

程序按仓库 ID 跟踪更名。源仓库从清单消失时，已有镜像和归档继续保留。子模块记录指向的提交，依赖仓库需单独备份。归档范围不含 Actions 密钥、运行日志与产物、Packages、外部依赖和访问权限设置。

> [!IMPORTANT]
> 镜像会强制同步分支和标签，并清除源端已删除的引用。请把开发工作放在源仓库。Drive 归档采用明文文件，私有仓库的内容也可被目录读者查看。

## 首次部署

使用带 systemd 的 Linux 主机、Docker Engine 和 Compose v2。存储脚本需要 root、ext4、loop 设备、直接 I/O 和 `fstrim` 支持。构建脚本提供 amd64 和 arm64 工具包。

### 1. 准备配置

在固定路径下部署。以下命令使用空目录 `/opt/github-backup`。

```bash
sudo git clone --branch v2.0.0 https://github.com/AaronL725/GitHub-Backup.git /opt/github-backup
cd /opt/github-backup
sudo install -m 600 config.example.toml config.toml
sudoedit config.toml
```

按[配置模板](config.example.toml)填写凭据。源账号和目标账号必须是两个不同的 GitHub 个人账号。

| 配置项 | 所需访问权限 |
| --- | --- |
| `source_owner`、`source_token` | 读取本人拥有的仓库、Git、LFS、Wiki 和相关 API 数据。私有仓库也要授权。 |
| `destination_owner`、`destination_token` | 创建和管理私有仓库、关闭 Actions、设置默认分支、推送 Git 和 LFS。含工作流的仓库还需允许写入工作流文件。 |
| `drive_repository`、`drive_client_id`、`drive_client_secret`、`drive_refresh_token` | 启用 Drive API，用桌面 OAuth 客户端取得刷新令牌。默认目录为 `gdrive:GitHub-Backup`。 |
| `telegram_token`、`telegram_user_id` | 用 BotFather 创建机器人，填写获授权用户的数字 ID，并在私聊中发送 `/start`。 |

<details>
<summary>限制备份范围、保护已有仓库或调整工作盘大小</summary>

- `include_repo_ids` 留空时，程序备份源令牌可见且归源账号所有的仓库。填写数字 ID 可限定范围。
- `protected_destination_ids` 填写目标账号中需要保护的仓库 ID。程序拒绝向这些仓库写入。
- 如果启用了 Wiki 却无法读取，请先核对权限。确认仓库从未初始化 Wiki 后，再将其 ID 加到 `empty_wiki_ids`。
- `local_storage_limit_bytes` 默认是 8,000,000,000 字节。`minimum_free_bytes` 默认预留 1 GiB。首次建盘前按最大仓库、LFS、单个附件及恢复需求选定容量。已有镜像文件的大小必须与配置一致。

</details>

### 2. 建立工作盘并检查配置

```bash
sudo docker compose build scheduler
sudo bash scripts/setup-storage.sh --no-start
sudo docker compose run --rm scheduler doctor
sudo docker compose run --rm scheduler inventory
```

脚本创建稀疏磁盘文件 `storage.img`，挂载到 `storage/`，并将配置文件交给容器用户 `10001:10001`。`doctor` 检查工具版本、凭据是否齐全和工作盘容量。`inventory` 请求源账号的仓库清单，核对私有仓库是否可见并记下仓库 ID。

### 3. 初始化归档并启动

**仅首次使用空的 Drive 目录时执行以下命令。** 接入已有归档时跳过此步。

```bash
sudo docker compose run --rm scheduler init-archive
```

启动服务并查看首次同步进度。

```bash
sudo systemctl enable --now github-backup-compose.service
sudo docker compose ps
sudo docker compose logs --tail 50 scheduler
```

## 检查备份

容器的 `healthy` 表示服务心跳正常。等首次同步完成后，用 `status` 检查备份结果。以下命令要求活跃仓库在最近一小时内完成过 Git 和元数据检查。

```bash
sudo docker compose exec scheduler ghbackup status --max-age 3600
```

确认 JSON 中 `healthy` 为 `true`。若命令以非零状态退出，查看 `task_runs` 中的 `errors`，以及各仓库的 `pending`、`drive_pending` 和 `publish_pending`。采集期间可能短暂出现待处理状态。

**选择一个仓库做读回校验。** 输入 `status` 返回的 `repo_id`。

```bash
read -r -p '源仓库 ID: ' repo_id
sudo docker compose exec -T scheduler ghbackup --wait-lock verify --repo-id "$repo_id"
```

成功时返回 `"errors":[]`。程序从 Drive 读回 Git 和元数据，运行 `git fsck`，核对引用、LFS 对象与文件清单，并逐个流式校验 Release 附件的 SHA-256。校验结束后删除临时文件。

## 恢复数据

> [!WARNING]
> 恢复目录与备份任务共用工作盘。清理任务默认删除 `/restore` 下修改时间超过 24 小时的顶层条目。请及时将需要保留的文件复制到工作盘以外。可用 `restore_retention_hours` 调整期限。

在部署主机上打开 Bash，执行下面的命令。用 `status` 找到源仓库的 `repo_id`。若本地状态已丢失，运行 `backup snapshots` 可从 Drive 列出所有仓库的恢复点。

```bash
cd /opt/github-backup
backup() {
    sudo docker compose exec -T scheduler ghbackup --wait-lock "$@"
}
backup status
read -r -p '源仓库 ID: ' repo_id
```

### 找回误删的分支

列出仓库的恢复点。从结果中找到删除前、`category` 为 `git` 且 `complete` 为 `true` 的记录。

```bash
backup snapshots --repo-id "$repo_id"
```

输入该记录的完整 `id`。目标目录必须是 `/restore` 下的新目录。

```bash
read -r -p 'Git 恢复点 ID: ' point_id
backup restore --repo-id "$repo_id" --category git --snapshot "$point_id" --target /restore/branch
sudo docker compose exec scheduler git --git-dir="/restore/branch/repos/$repo_id/git/repository.git" branch --list
```

确认返回 `"verified":true`，并在分支列表中找到所需分支。恢复操作只写本地文件，后续由你决定要推回哪些引用。

### 取回最新代码和元数据

```bash
backup restore --repo-id "$repo_id" --target /restore/latest
```

默认分别取 Git 和元数据的最新完整恢复点，两者的采集时间可能不同。只需要其中一类时，传入 `--category git` 或 `--category metadata`。完整恢复会写出附件本体，工作盘需要容纳全部所选文件和预留空间。

在宿主机的 `storage/restore/latest/repos/<仓库ID>/` 下查看结果。Git 裸仓库位于 `git/repository.git/`，协作记录位于 `metadata/export/`。用 `metadata/releases/inventory.json` 中的 `original_name` 和 `path` 对照附件原名与存储位置。

## 运行维护

调度器按 `telegram_timezone` 运行，默认使用 `Asia/Shanghai`。任务串行执行，同类任务积压时合并排队。

| 任务 | 触发时间 |
| --- | --- |
| 检查 Git 引用并同步镜像 | 每 5 分钟 |
| 更新元数据 | 每小时第 02、17、32、47 分钟。距上次全量采集满 24 小时后执行全量刷新。 |
| 清理临时文件和过期恢复目录 | 每小时第 09 分钟，以及同步、校验和恢复前 |
| `verify` 归档校验 | 每周日 04:17 |
| `drill` 恢复演练 | 每月 1 日 05:17 |

`verify` 和 `drill` 使用相同的临时恢复流程，各自轮换选择一个仓库。需要保留文件或检查展开的源码时，执行 `restore`。

### Telegram 私聊

机器人只响应指定用户的私聊。新出现的隐私或校验异常会触发告警。普通错误需在至少 10 分钟后再次失败，网络或限流故障需至少 30 分钟。同一持续故障只提醒一次。日常进度和恢复结果可随时查询，机器人不推送日报。

| 查询 | 操作 |
| --- | --- |
| `/status` 总览 · `/repos` 仓库进度 · `/errors` 当前问题 | `/backup` 增量备份 · `/verify` 归档校验 · `/drill` 恢复演练 |
| `/history` 手动任务结果 · `/help` 命令帮助 | `/restore` 查看恢复说明，实际恢复在主机上执行 |

<details>
<summary>Drive 中断、镜像写入受限或工作盘不足时如何处理</summary>

- Drive 暂时不可用或配额耗尽时，待上传数据保存在本地。恢复授权或释放配额后，后续同步按顺序补传。保留 `storage/data/drive-queue/` 和 `state.json`。
- 目标 GitHub 写入受限时，Drive 采集可以继续。用 `status` 查看 `publish_retry_at`。目标仓库变为公开时，程序尝试恢复私有状态并中止本次发布。
- 工作盘不足时，用 `df -h storage` 检查可用空间。先移出已恢复的文件，再检查待上传队列。历史恢复依赖 Drive 中的 `历史/`、`恢复点/` 和 `_系统/`，请保留这些目录。

</details>

<details>
<summary>源码与本地验证</summary>

[命令与调度](cmd/ghbackup) · [采集与镜像](internal/backup) · [GitHub 导出](internal/github) · [Drive 归档与恢复](internal/archive) · [Telegram](internal/bot) · [配置与存储](internal/core)

在仓库根目录运行与 [CI](.github/workflows/ci.yml) 相同的测试构建。测试阶段检查 Go 格式，运行 `go vet` 和竞态测试。生产镜像使用[锁定版本及校验值](deploy/tools.lock.json)安装 Git LFS 和 rclone。

```bash
docker build --target test .
docker compose build scheduler
```

</details>
