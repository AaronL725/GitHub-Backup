# GitHub Backup

复制 `config.example.toml` 为 `config.toml`，填好凭据并设为 `0600`。Drive 以明文保存版本。仅首次部署到空目录时运行 `init-archive`。

```sh
docker compose build scheduler
sudo bash scripts/setup-storage.sh --no-start
docker compose run --rm scheduler init-archive
sudo systemctl enable --now github-backup-compose.service
docker compose exec scheduler ghbackup status
docker compose exec scheduler ghbackup --wait-lock verify
docker compose exec scheduler ghbackup --wait-lock restore --repo-id ID --target /restore/new
```
