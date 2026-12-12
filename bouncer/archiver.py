"""
Cold log archival and local NDJSON storage.
Appends events to daily NDJSON files and handles non-blocking Google Drive
snapshot archival when configured.
"""

import asyncio
from datetime import datetime, timezone
import json
import logging
import os
from pathlib import Path
from typing import Any, Dict, List, Optional

logger = logging.getLogger("bouncer.archiver")


class NdjsonLogger:
    """
    Appends events to local daily NDJSON files.
    Non-blocking to the main event loop.
    """

    def __init__(self, log_dir: str = "logs"):
        self.log_dir = Path(log_dir)
        self.log_dir.mkdir(parents=True, exist_ok=True)
        self._lock = asyncio.Lock()

    def _get_daily_filepath(self, dt: Optional[datetime] = None) -> Path:
        if dt is None:
            dt = datetime.now(timezone.utc)
        date_str = dt.strftime("%Y-%m-%d")
        return self.log_dir / f"irc-{date_str}.ndjson"

    def _append_sync(self, filepath: Path, lines: List[str]):
        # flush + fsync per append batch: the ndjson log is the archive
        # source of truth, so a crash must not take buffered convo with
        # it. batches are small and infrequent; failure stays non-blocking
        # (caught and logged in log_events).
        with open(filepath, "a", encoding="utf-8") as f:
            for line in lines:
                f.write(line + "\n")
            f.flush()
            os.fsync(f.fileno())

    async def log_event(self, event_dict: Dict[str, Any]):
        """Append a single event to today's NDJSON file."""
        await self.log_events([event_dict])

    async def log_events(self, events: List[Dict[str, Any]]):
        """Append a list of events to today's NDJSON file."""
        if not events:
            return

        json_lines = [json.dumps(ev, ensure_ascii=False) for ev in events]
        filepath = self._get_daily_filepath()

        async with self._lock:
            try:
                await asyncio.to_thread(self._append_sync, filepath, json_lines)
            except Exception as exc:
                logger.error("Failed to write NDJSON log to %s: %s", filepath, exc)


class DriveArchiver:
    """
    Background worker for flushing cold log files to Google Drive.
    Never blocks the main IRC / KV loop.
    """

    def __init__(
        self,
        log_dir: str = "logs",
        flush_interval_sec: int = 3600,
        drive_folder_id: Optional[str] = None,
        service_account_key: Optional[str] = None,
    ):
        self.log_dir = Path(log_dir)
        self.flush_interval_sec = flush_interval_sec
        self.drive_folder_id = drive_folder_id
        self.service_account_key = service_account_key
        self._task: Optional[asyncio.Task] = None
        self._running = False

    def start(self):
        if not self._running:
            self._running = True
            self._task = asyncio.create_task(self._archive_loop())
            logger.info(
                "DriveArchiver started (interval: %ds, folder: %s)",
                self.flush_interval_sec,
                self.drive_folder_id,
            )

    async def stop(self):
        self._running = False
        if self._task and not self._task.done():
            self._task.cancel()
            try:
                await self._task
            except asyncio.CancelledError:
                pass
        logger.info("DriveArchiver stopped")

    async def _archive_loop(self):
        while self._running:
            try:
                await asyncio.sleep(self.flush_interval_sec)
                await self._run_flush()
            except asyncio.CancelledError:
                break
            except Exception as exc:
                logger.error("Error during scheduled Drive archival: %s", exc)

    async def _run_flush(self):
        """
        Identify completed (previous days') log files and upload them.
        Executed in a background thread to prevent any event loop stalls.
        """
        today_file = self.log_dir / f"irc-{datetime.now(timezone.utc).strftime('%Y-%m-%d')}.ndjson"

        # Find rotated log files from previous days
        candidate_files = []
        for file in self.log_dir.glob("irc-*.ndjson"):
            if file != today_file:
                marker = file.with_suffix(".uploaded")
                if not marker.exists():
                    candidate_files.append(file)

        if not candidate_files:
            logger.debug("No rotated log files to archive to Google Drive")
            return

        for log_file in candidate_files:
            try:
                await asyncio.to_thread(self._upload_file_to_drive, log_file)
                # Mark as uploaded
                marker = log_file.with_suffix(".uploaded")
                marker.touch()
                logger.info("Archived %s to Google Drive successfully", log_file.name)
            except Exception as exc:
                logger.error("Failed uploading %s to Google Drive: %s", log_file.name, exc)

    def _upload_file_to_drive(self, filepath: Path):
        """
        Upload logic for Google Drive.
        If service account and folder are provided, executes upload.
        """
        logger.info(
            "Cold archive upload initiated for %s (folder: %s)",
            filepath,
            self.drive_folder_id,
        )
        # Note: If google-api-python-client is not installed in the environment,
        # we log this cleanly without throwing an unhandled exception or breaking.
        try:
            # Check for Google client libraries or custom upload webhook
            from google.oauth2 import service_account  # type: ignore
            from googleapiclient.discovery import build  # type: ignore
            from googleapiclient.http import MediaFileUpload  # type: ignore

            if not self.service_account_key:
                logger.warning("No service account key configured for Drive upload")
                return

            creds = service_account.Credentials.from_service_account_file(
                self.service_account_key,
                scopes=["https://www.googleapis.com/auth/drive.file"],
            )
            service = build("drive", "v3", credentials=creds)

            file_metadata = {
                "name": filepath.name,
                "parents": [self.drive_folder_id] if self.drive_folder_id else [],
            }
            media = MediaFileUpload(str(filepath), mimetype="application/x-ndjson")
            service.files().create(body=file_metadata, media_body=media, fields="id").execute()
            logger.info("Successfully uploaded %s to Google Drive via API", filepath.name)
        except ImportError:
            logger.warning(
                "google-api-python-client not installed; skipping Google Drive API upload for %s. "
                "Local NDJSON log is preserved at %s.",
                filepath.name,
                filepath,
            )
        except Exception as exc:
            logger.error("Drive API upload error for %s: %s", filepath, exc)
            raise
