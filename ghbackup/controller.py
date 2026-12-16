from __future__ import annotations

import copy
import datetime as dt
import importlib.util
import json
import os
import tempfile
from pathlib import Path
import shutil
import subprocess
import sys
import uuid

from .archive import Archive, DriveFull, DriveUnavailable
from .common import BackupError, atomic_json, read_json, run, utcnow
from .exporter import validate_metadata, verify_checksums, recover_rename
from .git import Git, github_clone_url
from .github import GitHub, backup_releases, check_write_cooldown
from .storage import Storage


UNSUPPORTED = {
    "actions_secrets": "Values cannot be exported; keep original values in a password manager.",
    "actions_logs_artifacts": "Not collected by this version; subject to source retention.",
    "packages": "Not collected; use registry-specific export for package blobs.",
    "external_dependencies": "Third-party submodules, external LFS and arbitrary linked files need separate coverage.",
    "access_settings": "Collaborators, deploy keys and execution credentials are not replicated.",
}


LARGE_GIT_PUSH_BYTES = 2 * 1024**3


class PublishDeferred(BackupError):
    pass


def backup_name(name, repo_id):
    suffix = "--" + str(int(repo_id))
    return name[: 100 - len(suffix)] + suffix


def age_seconds(timestamp):
    if not timestamp:
        return float("inf")
    return (
        dt.datetime.now(dt.timezone.utc) - dt.datetime.fromisoformat(timestamp)
    ).total_seconds()


class Controller:
    def __init__(self, config, *, source=None, destination=None, archive=None):
        self.c = config
        self.root = config.root
        self.state = read_json(
            self.root / "state.json", {"schema": 1, "repositories": {}}
        )
        if self.state.get("schema") != 1:
            raise BackupError("Unsupported state schema")
        self.source = source or GitHub(
            config.source_token,
            timeout=config.http_timeout_seconds,
            retries=config.api_retries,
        )
        self.destination = destination or GitHub(
            config.destination_token,
            writable=True,
            timeout=config.http_timeout_seconds,
            retries=config.api_retries,
            protected_repository_ids=config.protected_destination_ids,
            cooldown_file=config.root / "destination-backoff.json",
            cooldown_seconds=config.destination_write_cooldown_seconds,
        )
        self.archive = archive or Archive(config)
        self.source_git = Git(self.source.token, config.command_timeout_seconds)
        self.destination_git = Git(
            self.destination.token,
            config.command_timeout_seconds,
            write_guard=lambda: check_write_cooldown(
                self.root / "destination-backoff.json"
            ),
        )
        self._audit_cache = {}
        self._drive_available = True
        self._drive_full = False
        self._restore_errors = []

    def save(self):
        atomic_json(self.root / "state.json", self.state)

    def record_run(self, kind, errors):
        report = {"at": utcnow(), "kind": kind, "errors": errors}
        self.state["last_run"] = report
        runs = self.state.setdefault("runs", {})
        for category in ["git", "metadata"] if kind == "all" else [kind]:
            runs[category] = report
        self.save()
        try:
            from .telemetry import emit

            emit(self.root, kind, report)
        except Exception as exc:
            self.state["notification_warning"] = type(exc).__name__
            self.save()

    def recovery_files(self):
        recovery = self.root / "recovery"
        shutil.copytree(
            Path(__file__).parent,
            recovery / "ghbackup",
            dirs_exist_ok=True,
            ignore=shutil.ignore_patterns("__pycache__", "*.pyc"),
        )
        spec = importlib.util.find_spec("github_backup")
        if spec and spec.submodule_search_locations:
            shutil.copytree(
                Path(next(iter(spec.submodule_search_locations))),
                recovery / "github_backup",
                dirs_exist_ok=True,
                ignore=shutil.ignore_patterns("__pycache__", "*.pyc"),
            )
        # Recovery configuration must never contain credentials.
        values = self.c.public_values()
        text = (
            "\n".join(f"{key} = {json.dumps(value)}" for key, value in values.items())
            + "\n"
        )
        (recovery / "config.example.toml").write_text(text)
        (recovery / "RESTORE.txt").write_text(
            "Files are plain text/binary, not encrypted. The code directory is the default branch; "
            "Git history contains all captured branches, tags, PR refs and LFS objects. "
            "If a restore point says code_exported=false, restore its Git history and check out the default branch for readable code. "
            "Use ghbackup snapshots and ghbackup restore to reconstruct a restore point from current files "
            "and older file versions. Google Drive access is required; source GitHub credentials are not.\n"
        )

    def identities(self, roles=("source", "destination")):
        for role in roles:
            user = getattr(self, role).get("/user")
            owner = getattr(self.c, role + "_owner")
            if user["login"].lower() != owner.lower() or user.get("type") != "User":
                raise BackupError(
                    f"{role} credential does not identify the configured personal account"
                )
            key = role + "_owner_id"
            if self.state.get(key, user["id"]) != user["id"]:
                raise BackupError(f"{role} account ID changed")
            self.state[key] = user["id"]
        if self.state.get("source_owner_id") == self.state.get("destination_owner_id"):
            raise BackupError("Source and destination account IDs are identical")
        self.save()

    def discover(self):
        # Complete pagination first. A failed/partial listing never means deletion.
        repos = [
            r
            for r in self.source.pages(
                "/user/repos", {"affiliation": "owner", "sort": "full_name"}
            )
            if r["owner"]["id"] == self.state["source_owner_id"]
        ]
        seen = set()
        for repo in repos:
            rid = str(int(repo["id"]))
            seen.add(rid)
            github_clone_url(repo)
            if self.c.include_repo_ids and int(rid) not in self.c.include_repo_ids:
                if rid in self.state["repositories"]:
                    self.state["repositories"][rid]["source_status"] = (
                        "excluded_preserved"
                    )
                continue
            entry = self.state["repositories"].setdefault(
                rid, {"aliases": [], "target_id": None}
            )
            old = entry.get("name")
            if old and old != repo["name"] and old not in entry["aliases"]:
                entry["aliases"].append(old)
            entry.update(
                name=repo["name"],
                full_name=repo["full_name"],
                source_status="accessible",
            )
            entry["source"] = repo
            entry.pop("source_missing_since", None)
        for rid, entry in self.state["repositories"].items():
            if rid not in seen:
                entry["source_status"] = "not_listed_preserved"
                entry.setdefault("source_missing_since", utcnow())
        self.state["last_discovery"] = utcnow()
        self.save()
        return repos

    def checked_target(self, entry, *, disable_actions=False):
        path = f"/repos/{self.c.destination_owner}/{entry['target_name']}"
        target = self.destination.get(path)
        if target["id"] in self.c.protected_destination_ids:
            raise BackupError(
                "Existing destination repository is protected; no settings or code will be changed"
            )
        if (
            target["id"] != entry["target_id"]
            or target["owner"]["id"] != self.state["destination_owner_id"]
        ):
            raise BackupError("Destination repository identity mismatch")
        if target.get("fork"):
            raise BackupError(
                "Destination must be an independent repository, not a fork"
            )
        if not target.get("private"):
            self.destination.call("PATCH", path, {"private": True})
            # Stop this run even if repair worked: possible exposure deserves an alert.
            raise BackupError(
                "Destination was public; privacy repair requested; upload stopped"
            )
        if target.get("archived"):
            raise BackupError(
                "Destination is archived; preserving it without changing archive status"
            )
        if disable_actions:
            self.destination.call(
                "PUT", path + "/actions/permissions", {"enabled": False}
            )
        return target

    def ensure_target(self, rid, entry):
        wanted = backup_name(entry["name"], rid)
        marker = f"ghbackup source-id={rid} owner-id={self.state['source_owner_id']}"
        created = False
        if entry.get("target_id") is None:
            path = f"/repos/{self.c.destination_owner}/{wanted}"
            target = self.destination.optional(path)
            if target and target["id"] in self.c.protected_destination_ids:
                raise BackupError(
                    "Destination name belongs to a protected existing repository"
                )
            # Allows crash recovery between repository creation and state fsync;
            # never adopts unrelated existing repositories by name alone.
            if target is not None and target.get("description") != marker:
                raise BackupError(
                    "Destination name collision; refusing to adopt an unrelated repository"
                )
            if target is None:
                target = self.destination.call(
                    "POST",
                    "/user/repos",
                    {
                        "name": wanted,
                        "private": True,
                        "auto_init": False,
                        "description": marker,
                        "has_issues": False,
                        "has_wiki": False,
                        "has_projects": False,
                    },
                )
            created = True
            entry.update(target_id=target["id"], target_name=target["name"])
            self.save()
        target = self._audit_cache.get(rid)
        if (
            created
            or not target
            or target["id"] != entry["target_id"]
            or target["name"] != entry["target_name"]
        ):
            target = self.checked_target(entry, disable_actions=created)
        if target["name"] != entry["target_name"]:
            # GET may follow GitHub's rename redirect after a crash between PATCH
            # and local fsync. Reconcile by ID before issuing another mutation.
            entry["target_name"] = target["name"]
            self.save()
        if entry["target_name"] != wanted:
            collision = self.destination.optional(
                f"/repos/{self.c.destination_owner}/{wanted}"
            )
            if collision and collision["id"] != entry["target_id"]:
                raise BackupError("Rename collision; old destination preserved")
            target = self.destination.call(
                "PATCH",
                f"/repos/{self.c.destination_owner}/{entry['target_name']}",
                {"name": wanted},
            )
            if target["id"] != entry["target_id"]:
                raise BackupError("Repository identity changed during rename")
            entry["target_name"] = target["name"]
            self.save()
            target = self.checked_target(entry)
        return target

    def flush(self, rid, entry):
        pending = entry.get("pending")
        if not pending:
            return
        # begin() fsyncs intent before collection. A process can die before the
        # empty category/source paths are created; make that partial capture valid.
        folder = self.root / "repos" / rid
        (folder / pending["category"]).mkdir(parents=True, exist_ok=True, mode=0o700)
        if not (folder / "source.json").exists():
            atomic_json(folder / "source.json", entry["source"])
        if entry.get("drive_pending") or not self._drive_available or self._drive_full:
            self.queue_capture(rid, entry)
            if self._drive_full:
                raise DriveFull()
            raise BackupError("Drive backlog retained; new capture queued in order")
        try:
            snapshot = self.archive.backup(
                rid, pending["category"], complete=pending["ready"]
            )
        except Exception as exc:
            if isinstance(exc, DriveFull):
                self._drive_full = True
            elif isinstance(exc, DriveUnavailable):
                self._drive_available = False
            else:
                try:
                    self.archive.available()
                except Exception:
                    self._drive_available = False
            self.queue_capture(rid, entry)
            if isinstance(exc, DriveFull):
                raise
            message = str(exc) if isinstance(exc, BackupError) else type(exc).__name__
            raise BackupError(message) from None

        if pending["ready"]:
            category = pending["category"]
            entry[category + "_snapshot"] = snapshot
            entry[category + "_archived_at"] = utcnow()
            if category == "git":
                entry["publish_pending"] = True
                entry["git_retry"] = False
            if category == "metadata":
                entry["metadata_force_full"] = False
                if pending.get("full"):
                    entry["metadata_full_at"] = utcnow()
        entry.pop("pending")
        self.save()

    def queue_capture(self, rid, entry):
        """Keep a durable local version while Drive is offline; GitHub can publish it."""
        pending = entry["pending"]
        category = pending["category"]
        source = self.root / "repos" / rid / category
        Storage(self.c).ensure_space()
        queue = self.root / "drive-queue" / (".building-" + uuid.uuid4().hex)
        queue.mkdir(parents=True, mode=0o700)

        def copy_file(src, dst):
            parts = Path(src).relative_to(source).parts
            if (
                category == "git"
                and parts[0] in {"repository.git", "wiki.git"}
                and (parts[1:2] == ("objects",) or parts[1:3] == ("lfs", "objects"))
            ):
                os.link(src, dst)
            else:
                shutil.copy2(src, dst)

        target = queue / "repos" / rid / category
        shutil.copytree(source, target, copy_function=copy_file)
        shutil.copy2(
            self.root / "repos" / rid / "source.json", target.parent / "source.json"
        )
        if (self.root / "recovery").exists():
            shutil.copytree(self.root / "recovery", queue / "recovery")
        atomic_json(queue / "state.json", self.state)
        atomic_json(
            queue / "capture.json",
            {
                "at": pending["started_at"],
                "repo_id": rid,
                "category": category,
                "complete": pending["ready"],
            },
        )
        queue.rename(queue.with_name(queue.name.removeprefix(".building-")))
        # Persist files and the visible queue name before acknowledging capture.
        subprocess.run(["sync", "-f", str(queue.parent)], check=True)
        if pending["ready"]:
            entry[category + "_local_capture"] = True
        entry["drive_pending"] = True
        if pending["ready"] and category == "metadata" and pending.get("content_hash"):
            entry["metadata_content_hash"] = pending["content_hash"]
        if pending["ready"] and category == "git":
            entry["git_retry"] = False
            entry["publish_pending"] = True
        entry.pop("pending")
        self.save()

    def drain_queue(self):
        folders = sorted(
            (
                p
                for p in (self.root / "drive-queue").glob("*")
                if not p.name.startswith(".")
            ),
            key=lambda p: p.stat().st_mtime_ns,
        )
        errors, blocked = [], set()
        jobs = []
        for folder in folders:
            ids = [p.name for p in (folder / "repos").glob("*")]
            for rid in ids:
                if rid in self.state["repositories"]:
                    self.state["repositories"][rid]["drive_pending"] = True
            try:
                capture = read_json(folder / "capture.json")
                rid = capture["repo_id"]
                if (
                    ids != [rid]
                    or rid not in self.state["repositories"]
                    or capture["category"] not in ("git", "metadata")
                    or type(capture["complete"]) is not bool
                ):
                    raise BackupError("Queue repository identity mismatch")
                jobs.append((folder, capture))
            except Exception as exc:
                jobs.append((folder, None))
                errors.append(
                    {
                        "stage": "queue",
                        "repo_ids": ids,
                        "task": folder.name,
                        "error": type(exc).__name__,
                    }
                )
        self.save()
        for folder, capture in jobs:
            if capture is None:
                blocked.update(p.name for p in (folder / "repos").glob("*"))
                continue
            rid = capture["repo_id"]
            if rid in blocked:
                continue
            try:
                source = read_json(folder / "repos" / rid / "source.json", {})
                if type(source.get("id")) is not int or str(source["id"]) != rid:
                    raise BackupError("Queued source repository identity mismatch")
                if capture["complete"]:
                    resource = folder / "repos" / rid / capture["category"]
                    required = (
                        "manifest.json"
                        if capture["category"] == "git"
                        else "checksums.json"
                    )
                    if not (resource / required).is_file():
                        raise BackupError(
                            "Completed queue capture is missing its manifest"
                        )
                    verify_restored(folder, rid)
            except Exception as exc:
                blocked.add(rid)
                errors.append(
                    {
                        "repo_id": rid,
                        "stage": "queue",
                        "task": folder.name,
                        "error": str(exc)
                        if isinstance(exc, BackupError)
                        else type(exc).__name__,
                    }
                )
                continue
            config = copy.copy(self.c)
            config.data_dir = str(folder)
            try:
                snapshot = Archive(config).backup(
                    rid, capture["category"], complete=capture["complete"]
                )
            except DriveFull:
                self._drive_full = True
                break
            except Exception as exc:
                blocked.add(rid)
                errors.append(
                    {
                        "repo_id": rid,
                        "stage": "queue",
                        "task": folder.name,
                        "error": str(exc)
                        if isinstance(exc, BackupError)
                        else type(exc).__name__,
                    }
                )
                if isinstance(exc, DriveUnavailable):
                    self._drive_available = False
                else:
                    try:
                        self.archive.available()
                    except Exception:
                        self._drive_available = False
                if not self._drive_available:
                    errors.append(
                        {
                            "stage": "archive",
                            "error": "Drive unavailable; remaining uploads deferred",
                        }
                    )
                    break
                continue
            entry = self.state["repositories"][rid]
            if capture["complete"]:
                entry[capture["category"] + "_snapshot"] = snapshot
                entry[capture["category"] + "_archived_at"] = utcnow()
            self.save()
            shutil.rmtree(folder)
        remaining = set()
        for folder in (self.root / "drive-queue").glob("*"):
            if not folder.name.startswith("."):
                remaining.update(p.name for p in (folder / "repos").glob("*"))
        for rid, entry in self.state["repositories"].items():
            if rid in remaining:
                entry["drive_pending"] = True
            else:
                entry.pop("drive_pending", None)
        self.save()
        return errors

    def begin(self, rid, entry, category, *, full=False):
        if entry.get("pending"):
            raise BackupError("Unarchived previous capture; collection refused")
        if category == "git":
            cache = self.root / "repos" / rid / "git"
            cached = (
                Storage.tree_bytes(cache)
                if (cache / "repository.git").exists() or (cache / "wiki.git").exists()
                else 0
            )
            repository_size = max(
                0, int(entry.get("source", {}).get("size") or 0) * 1024
            )
            additional = max(cached, repository_size)
            if not Storage(self.c).fits(additional):
                raise BackupError(
                    "Local work disk cannot safely hold another Git capture; "
                    "the queued version is retained"
                )
        else:
            Storage(self.c).ensure_space()
        (self.root / "repos" / rid).mkdir(parents=True, exist_ok=True, mode=0o700)
        entry["pending"] = {
            "category": category,
            "ready": False,
            "started_at": utcnow(),
            "full": full,
        }
        if category == "metadata":
            entry["metadata_force_full"] = True
        self.save()
        (self.root / "repos" / rid / category).mkdir(
            parents=True, exist_ok=True, mode=0o700
        )
        atomic_json(self.root / "repos" / rid / "source.json", entry["source"])

    def ready(self, rid, entry):
        entry["pending"]["ready"] = True
        self.save()
        self.flush(rid, entry)

    def collect_git(self, rid, entry):
        repo = entry["source"]
        folder = self.root / "repos" / rid / "git"
        git_dir = folder / "repository.git"
        url = github_clone_url(repo)
        before = read_json(folder / "manifest.json", {})
        refs = self.source_git.remote_refs(url)
        wiki_url = url[:-4] + ".wiki.git"
        wiki_refs, wiki_status = {}, "disabled"
        if repo.get("has_wiki"):
            try:
                wiki_refs = self.source_git.remote_refs(wiki_url)
                wiki_status = "present" if wiki_refs else "empty"
            except BackupError:
                wiki_refs = before.get("wiki_refs", {})
                if before.get("wiki_refs") or (
                    int(rid) not in self.c.empty_wiki_ids
                    and not self.c.attest_uninitialized_wikis
                ):
                    # Code and wiki are collected separately below: preserve code even
                    # if the wiki's absence cannot be distinguished from lack of access.
                    wiki_status = "unavailable_or_uninitialized"
                else:
                    wiki_status = "attested_empty"
        expected = {
            "refs": refs,
            "wiki_refs": wiki_refs,
            "wiki_status": wiki_status,
            "default_branch": repo.get("default_branch"),
        }
        current = {k: before.get(k) for k in expected}
        if (
            expected == current
            and (entry.get("git_snapshot") or entry.get("git_local_capture"))
            and not entry.get("git_retry")
        ):
            if wiki_status == "unavailable_or_uninitialized":
                raise BackupError(
                    "Enabled wiki is inaccessible or uninitialized; explicit attestation required"
                )
            entry["git_checked_at"] = utcnow()
            self.save()
            return
        if (
            self.c.evict_completed_cache
            and wiki_refs
            and wiki_status == "unavailable_or_uninitialized"
            and not (folder / "wiki.git").exists()
        ):
            self.hydrate(rid, entry, "git")
        self.begin(rid, entry, "git")
        entry["git_retry"] = True
        self.save()
        self.source_git.fetch(url, git_dir, repo.get("default_branch"))
        check_lfs_space = lambda amount: Storage(self.c).ensure_space(amount)
        lfs = self.source_git.lfs(git_dir, ensure_space=check_lfs_space)
        if wiki_refs and wiki_status == "present":
            self.source_git.fetch(wiki_url, folder / "wiki.git", "master")
            self.source_git.lfs(folder / "wiki.git", ensure_space=check_lfs_space)
            expected["wiki_refs"] = self.source_git.refs(folder / "wiki.git")
            if expected["wiki_refs"] != self.source_git.remote_refs(wiki_url):
                raise BackupError("Wiki refs changed during collection; retry required")
        atomic_json(
            folder / "manifest.json",
            {**expected, "refs": self.source_git.refs(git_dir), "lfs": lfs},
        )
        atomic_json(self.root / "repos" / rid / "source.json", repo)
        self.ready(rid, entry)
        if wiki_status == "unavailable_or_uninitialized":
            raise BackupError(
                "Code archived; enabled wiki inaccessible or uninitialized"
            )
        entry["git_checked_at"] = utcnow()
        self.save()

    def collect_metadata(self, rid, entry, *, full=False):
        root = self.root / "repos" / rid
        metadata, baseline = root / "metadata", root / ".metadata-baseline"
        transaction = root / "metadata-transaction.json"
        shutil.rmtree(root / ".metadata-baseline-building", ignore_errors=True)
        if baseline.exists():
            if not read_json(transaction, {}).get("ready", False):
                shutil.rmtree(metadata, ignore_errors=True)
                baseline.rename(metadata)
            else:
                shutil.rmtree(baseline)
        if not metadata.exists() and entry.get("metadata_snapshot"):
            if not self._drive_available:
                raise BackupError(
                    "Historical metadata unavailable; collection paused until Drive recovers"
                )
            self.hydrate(rid, entry, "metadata")
        recover_rename(metadata / "export")
        if (metadata / "checksums.json").exists():
            verify_checksums(metadata)
            Storage(self.c).ensure_space(
                sum(p.stat().st_size for p in metadata.rglob("*") if p.is_file())
            )
            building = root / ".metadata-baseline-building"
            shutil.rmtree(building, ignore_errors=True)
            shutil.copytree(metadata, building)
            building.rename(baseline)
            subprocess.run(["sync", "-f", str(baseline)], check=True)
            atomic_json(transaction, {"ready": False})
        try:
            self._collect_metadata(rid, entry, full=full)
        except Exception:
            pending = entry.get("pending")
            if baseline.exists() and pending and not pending["ready"]:
                try:
                    self.flush(rid, entry)
                except BackupError:
                    if entry.get("pending"):
                        raise
                shutil.rmtree(metadata)
                baseline.rename(metadata)
            elif baseline.exists():
                shutil.rmtree(baseline)
            raise
        else:
            shutil.rmtree(baseline, ignore_errors=True)
        transaction.unlink(missing_ok=True)

    def _collect_metadata(self, rid, entry, *, full=False):
        existing = self.root / "repos" / rid / "metadata"
        if (existing / "checksums.json").exists():
            verify_checksums(existing)
        full = (
            full
            or entry.get("metadata_force_full", False)
            or age_seconds(entry.get("metadata_full_at")) >= 86400
        )
        self.begin(rid, entry, "metadata", full=full)
        root = self.root / "repos" / rid
        atomic_json(root / "source.json", entry["source"])
        metadata = root / "metadata"
        output = metadata / "export"
        args = [
            sys.executable,
            "-m",
            "ghbackup.exporter",
            root / "source.json",
            output,
            "--config",
            self.c.private_config_path,
        ]
        if full:
            args.append("--full")
        try:
            run(args, timeout=self.c.command_timeout_seconds)
        except BackupError:
            diagnostic = read_json(root / "metadata-diagnostic.json", {})
            if diagnostic.get("failed") and diagnostic.get("messages"):
                raise BackupError(
                    "Metadata export incomplete: " + diagnostic["messages"][0][:200]
                ) from None
            raise
        backup_releases(self.source, entry["source"], metadata / "releases")
        atomic_json(
            metadata / "coverage.json",
            {
                "collected_at": utcnow(),
                "full_refresh": full,
                "mode": "archive; old deleted items retained",
                "unsupported": UNSUPPORTED,
            },
        )
        # Include coverage.json itself in the checksum inventory.
        checksums = validate_metadata(metadata)
        if (root / ".metadata-baseline").exists():
            subprocess.run(["sync", "-f", str(metadata)], check=True)
            atomic_json(root / "metadata-transaction.json", {"ready": True})
        content = {
            name: digest
            for name, digest in checksums.items()
            if Path(name).name
            not in {"last_update", "reviews_last_update", "coverage.json"}
        }
        import hashlib

        signature = hashlib.sha256(
            json.dumps([entry["source"], content], sort_keys=True).encode()
        ).hexdigest()
        if (
            entry.get("metadata_snapshot") or entry.get("metadata_local_capture")
        ) and entry.get("metadata_content_hash") == signature:
            entry.pop("pending")
            entry["metadata_force_full"] = False
        else:
            entry["pending"]["content_hash"] = signature
            self.ready(rid, entry)
            entry["metadata_content_hash"] = signature
        entry["metadata_checked_at"] = utcnow()
        if full:
            entry["metadata_full_at"] = utcnow()
        self.save()

    def publish(self, rid, entry):
        if not entry.get("publish_pending"):
            return
        if (
            not (entry.get("git_snapshot") or entry.get("git_local_capture"))
            or entry.get("pending")
            or entry.get("git_retry")
        ):
            raise BackupError("Publishing requires a completed durable capture")
        retry_at = entry.get("publish_retry_at")
        if retry_at and dt.datetime.fromisoformat(retry_at) > dt.datetime.now(
            dt.timezone.utc
        ):
            raise PublishDeferred(
                "Private mirror retry is deferred after an earlier failure"
            )
        target = self.ensure_target(rid, entry)
        folder = self.root / "repos" / rid / "git" / "repository.git"
        if not folder.exists() and self.c.evict_completed_cache:
            self.hydrate(rid, entry, "git")
        manifest = read_json(folder.parent / "manifest.json")
        if self.source_git.refs(folder) != manifest["refs"]:
            raise BackupError("Local refs changed after archival")
        url = github_clone_url(target)
        branch = manifest.get("default_branch")
        expected = {
            k: v
            for k, v in manifest["refs"].items()
            if k.startswith(("refs/heads/", "refs/tags/"))
        }
        if (
            entry.get("published_at")
            and not manifest["lfs"]
            and target.get("default_branch") == branch
        ):
            actual = {
                k: v
                for k, v in self.destination_git.remote_refs(url).items()
                if k.startswith(("refs/heads/", "refs/tags/"))
            }
            if actual == expected:
                # A wiki/manifest-only archive does not require another write to
                # GitHub. Freshly verify privacy and identity, then acknowledge it.
                self.checked_target(entry)
                entry["publish_pending"] = False
                entry["published_at"] = utcnow()
                entry.pop("publish_failures", None)
                entry.pop("publish_retry_at", None)
                self.save()
                return
        target = self.checked_target(entry, disable_actions=True)
        # Set destination LFS URL explicitly: origin points at the source account.
        if manifest["lfs"]:
            self.destination_git.push_lfs(folder, url)
        path = f"/repos/{self.c.destination_owner}/{entry['target_name']}"
        # GitHub refuses deletion of its current default branch. Publish the new
        # default first, change the setting, then prune all captured branches/tags.
        if branch and f"refs/heads/{branch}" in manifest["refs"]:
            if Storage.tree_bytes(folder) >= LARGE_GIT_PUSH_BYTES:
                self.destination_git.push_branch_incremental(folder, url, branch)
            else:
                self.destination_git.command(
                    "-C",
                    folder,
                    "push",
                    url,
                    f"+refs/heads/{branch}:refs/heads/{branch}",
                )
            self.destination.call("PATCH", path, {"default_branch": branch})
        self.checked_target(entry)
        self.destination_git.push(folder, url, branch)
        self.checked_target(entry)
        entry["publish_pending"] = False
        entry["published_at"] = utcnow()
        entry.pop("publish_failures", None)
        entry.pop("publish_retry_at", None)
        self.save()

    def defer_publish(self, entry):
        failures = int(entry.get("publish_failures", 0)) + 1
        base = max(3600, self.c.destination_write_cooldown_seconds)
        delay = min(24 * 3600, base * (2 ** min(failures - 1, 10)))
        entry["publish_failures"] = failures
        entry["publish_retry_at"] = (
            dt.datetime.now(dt.timezone.utc) + dt.timedelta(seconds=delay)
        ).isoformat()
        self.save()

    def hydrate(self, rid, entry, category):
        Storage(self.c).ensure_space()
        if category == "git":
            manifest = read_json(self.root / "repos" / rid / "git/manifest.json")
            try:
                if self._drive_available:
                    return self.hydrate_drive(rid, entry, category)
            except Exception as exc:
                self._restore_errors.append(
                    {
                        "repo_id": rid,
                        "stage": "archive_restore",
                        "error": str(exc)
                        if isinstance(exc, BackupError)
                        else type(exc).__name__,
                    }
                )
            with tempfile.TemporaryDirectory(prefix=".hydrate-", dir=self.root) as t:
                target = Path(t) / "repos" / rid / "git"
                url = github_clone_url(entry["source"])
                self.source_git.fetch(
                    url, target / "repository.git", manifest.get("default_branch")
                )
                lfs = self.source_git.lfs(target / "repository.git")
                if (
                    self.source_git.refs(target / "repository.git") != manifest["refs"]
                    or lfs != manifest["lfs"]
                ):
                    raise BackupError(
                        "Source no longer matches captured Git version; repair refused"
                    )
                if manifest.get("wiki_refs"):
                    self.source_git.fetch(
                        url[:-4] + ".wiki.git", target / "wiki.git", "master"
                    )
                    self.source_git.lfs(target / "wiki.git")
                    if (
                        self.source_git.refs(target / "wiki.git")
                        != manifest["wiki_refs"]
                    ):
                        raise BackupError(
                            "Source Wiki no longer matches captured version"
                        )
                atomic_json(target / "manifest.json", manifest)
                verify_restored(Path(t), rid)
                folder = self.root / "repos" / rid / "git"
                folder.mkdir(parents=True, exist_ok=True)
                for path in target.iterdir():
                    destination = folder / path.name
                    if destination.is_dir():
                        shutil.rmtree(destination)
                    elif destination.exists():
                        destination.unlink()
                    shutil.move(path, destination)
            return
        return self.hydrate_drive(rid, entry, category)

    def hydrate_drive(self, rid, entry, category):
        with tempfile.TemporaryDirectory(prefix=".hydrate-", dir=self.root) as t:
            target = Path(t) / "restore"
            self.archive.restore(
                rid,
                target,
                entry[category + "_snapshot"],
                category=category,
                include_code=False,
            )
            verify_restored(target, rid)
            source = target / "repos" / rid / category
            if category == "git":
                expected = read_json(self.root / "repos" / rid / "git/manifest.json")
                if read_json(source / "manifest.json") != expected:
                    raise BackupError(
                        "Drive Git point does not match captured manifest"
                    )
                shutil.rmtree(source / "code", ignore_errors=True)
                folder = self.root / "repos" / rid / "git"
                folder.mkdir(parents=True, exist_ok=True)
                for path in source.iterdir():
                    destination = folder / path.name
                    if destination.exists():
                        if destination.is_dir():
                            shutil.rmtree(destination)
                        else:
                            destination.unlink()
                    shutil.move(path, destination)
            else:
                shutil.move(source, self.root / "repos" / rid / category)

    def evict_cache(self, rid, entry):
        if (
            not self.c.evict_completed_cache
            or entry.get("pending")
            or entry.get("drive_pending")
        ):
            return
        root = self.root / "repos" / rid
        if entry.get("git_snapshot") or entry.get("git_retry"):
            for name in ("repository.git", "wiki.git", "code"):
                shutil.rmtree(root / "git" / name, ignore_errors=True)
        if (
            entry.get("metadata_snapshot")
            and not entry.get("metadata_force_full")
            and (root / "metadata").exists()
        ):
            verify_checksums(root / "metadata")
            shutil.rmtree(root / "metadata")

    def sync(self, kind="all", *, full=False, yield_lock=None):
        self.recovery_files()
        errors = []
        self._restore_errors = []
        self._audit_cache = {}
        self._drive_full = False
        try:
            self.archive.available()
            self._drive_available = True
            self.archive.check_capacity()
            errors.extend(self.drain_queue() or [])
        except DriveFull:
            self._drive_full = True
        except Exception as exc:
            self._drive_available = False
            errors.append(
                {
                    "stage": "archive",
                    "error": str(exc)
                    if isinstance(exc, BackupError)
                    else type(exc).__name__,
                }
            )
        target_ok = True
        try:
            self.identities(("destination",))
        except Exception as exc:
            target_ok = False
            errors.append(
                {
                    "stage": "target",
                    "error": str(exc)
                    if isinstance(exc, BackupError)
                    else type(exc).__name__,
                }
            )
        # Upload queued generations even if the original account is now banned.
        for rid, entry in self.state["repositories"].items():
            try:
                self.flush(rid, entry)
            except DriveFull:
                pass
            except BackupError as exc:
                errors.append({"repo_id": rid, "stage": "archive", "error": str(exc)})
        target_blocked = set()
        # Audit only affects publication, never source collection.
        for rid, entry in self.state["repositories"].items():
            if target_ok and entry.get("target_id"):
                try:
                    self._audit_cache[rid] = self.checked_target(entry)
                except Exception as exc:
                    message = (
                        str(exc) if isinstance(exc, BackupError) else type(exc).__name__
                    )
                    target_blocked.add(rid)
                    errors.append(
                        {"repo_id": rid, "stage": "privacy", "error": message}
                    )
        try:
            self.identities(("source",))
            self.discover()
        except Exception as exc:
            errors.append(
                {
                    "stage": "discovery",
                    "error": str(exc)
                    if isinstance(exc, BackupError)
                    else type(exc).__name__,
                }
            )
            self.record_run(kind, errors)
            raise BackupError(
                "Source/destination identity or inventory unavailable; existing backups preserved"
            ) from None
        blocked = {
            e["repo_id"]
            for e in errors
            if e.get("repo_id")
            and e["stage"] == "archive"
            and self.state["repositories"][e["repo_id"]].get("pending")
        }
        for error in errors:
            if error["stage"] == "queue":
                blocked.update(error.get("repo_ids", []))
                if error.get("repo_id"):
                    blocked.add(error["repo_id"])
        for index, rid in enumerate(list(self.state["repositories"])):
            if index and yield_lock:
                yield_lock()
                self.state = read_json(self.root / "state.json")
                self._audit_cache = {}
            entry = self.state["repositories"][rid]
            if rid in blocked:
                continue
            try:
                self.flush(rid, entry)
            except DriveFull:
                pass
            except BackupError as exc:
                errors.append({"repo_id": rid, "stage": "archive", "error": str(exc)})
                continue
            if entry["source_status"] != "accessible":
                if entry["source_status"] == "excluded_preserved" or (
                    entry["source_status"] == "not_listed_preserved"
                    and entry.get("git_snapshot")
                    and entry.get("metadata_snapshot")
                ):
                    continue
                errors.append(
                    {
                        "repo_id": rid,
                        "stage": "discovery",
                        "error": "Source not listed and complete Git and metadata backups are missing",
                    }
                )
                continue
            try:
                if not target_ok or rid in target_blocked:
                    raise BackupError("Target unavailable; source collection continues")
                self.ensure_target(rid, entry)
                target_available = True
            except Exception as exc:
                message = (
                    str(exc) if isinstance(exc, BackupError) else type(exc).__name__
                )
                errors.append({"repo_id": rid, "stage": "target", "error": message})
                target_available = False
                entry["publish_pending"] = True
                self.save()
                # A destination outage must not prevent off-site collection.
            for category in ["git", "metadata"] if kind == "all" else [kind]:
                try:
                    if category == "git":
                        self.collect_git(rid, entry)
                        if (
                            target_available
                            and entry.get("git_snapshot")
                            and entry.get("target_id")
                        ):
                            target = self._audit_cache.get(rid) or self.checked_target(
                                entry
                            )
                            expected = {
                                k: v
                                for k, v in read_json(
                                    self.root / "repos" / rid / "git/manifest.json"
                                )["refs"].items()
                                if k.startswith(("refs/heads/", "refs/tags/"))
                            }
                            actual = {
                                k: v
                                for k, v in self.destination_git.remote_refs(
                                    github_clone_url(target)
                                ).items()
                                if k.startswith(("refs/heads/", "refs/tags/"))
                            }
                            if expected != actual:
                                entry["publish_pending"] = True
                                self.save()
                    else:
                        self.collect_metadata(rid, entry, full=full)
                except DriveFull:
                    pass
                except Exception as exc:
                    message = (
                        str(exc) if isinstance(exc, BackupError) else type(exc).__name__
                    )
                    errors.append({"repo_id": rid, "stage": category, "error": message})
                    # Preserve partially collected data before any subsequent mutation.
                    try:
                        self.flush(rid, entry)
                    except BackupError:
                        continue
                try:
                    if target_available:
                        self.publish(rid, entry)
                except PublishDeferred as exc:
                    errors.append(
                        {"repo_id": rid, "stage": "publish", "error": str(exc)}
                    )
                except Exception as exc:
                    message = (
                        str(exc) if isinstance(exc, BackupError) else type(exc).__name__
                    )
                    errors.append(
                        {"repo_id": rid, "stage": "publish", "error": message}
                    )
                    self.defer_publish(entry)
                try:
                    self.evict_cache(rid, entry)
                except BackupError as exc:
                    errors.append(
                        {"repo_id": rid, "stage": "cleanup", "error": str(exc)}
                    )
        errors.extend(self._restore_errors)
        if self._drive_full:
            errors.append({"stage": "archive", "error": str(DriveFull())})
        self.record_run(kind, errors)
        if errors:
            raise BackupError(
                f"{len(errors)} backup stage(s) incomplete; see status for repository IDs"
            )


def verify_restored(root: Path, repo_id: str):
    repo = root / "repos" / repo_id
    if not repo.is_dir():
        raise BackupError("Restored repository directory missing")
    git = Git()
    manifest = read_json(repo / "git" / "manifest.json")
    if manifest:
        folder = repo / "git" / "repository.git"
        git.command("-C", folder, "fsck", "--full", "--no-dangling")
        if (
            git.refs(folder) != manifest["refs"]
            or git.verify_lfs(folder) != manifest["lfs"]
        ):
            raise BackupError("Restored Git/LFS manifest mismatch")
        if manifest.get("wiki_refs"):
            wiki = repo / "git" / "wiki.git"
            git.command("-C", wiki, "fsck", "--full", "--no-dangling")
            if git.refs(wiki) != manifest["wiki_refs"]:
                raise BackupError("Restored wiki manifest mismatch")
            git.verify_lfs(wiki)
    if (repo / "metadata").exists():
        verify_checksums(repo / "metadata")
