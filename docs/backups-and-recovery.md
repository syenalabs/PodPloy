# Backups and recovery

## Backup types

### SQLite database snapshot

Use the Backups page to create a consistent SQLite online backup. Download it through the authenticated dashboard endpoint.

### Podman volume export

Select a named volume and create an export archive. Download the archive to off-host storage. The volume export does not automatically include the app's environment file or the application image.

### Restore a volume

Create the target Podman volume first if it does not exist, then use the dashboard Restore action. Podman import merges files into the existing volume. It may overwrite paths with matching names. Backup the current volume before importing.

## Database recovery (offline)

The database is encrypted-at-rest only for secret values; the SQLite file itself does not require a database password. The matching `~/.config/podploy/master.key` is mandatory to decrypt those values.

1. Download or copy the database snapshot and matching master key to protected storage.
2. Stop Podploy: `systemctl --user stop podploy.service`.
3. Preserve the current `podploy.db`, `podploy.db-wal`, and `podploy.db-shm` files as a separate recovery copy.
4. Replace `~/.local/share/podploy/podploy.db` with the selected snapshot.
5. Restore the matching `~/.config/podploy/master.key` (mode `0600`).
6. Verify the app environment files, Cloudflare environment file, Podman auth file, and Quadlet files are also present if the restored deployments need them.
7. Start Podploy: `systemctl --user start podploy.service`.

Do not use the volume restore endpoint to restore a SQLite database. Database restore through the dashboard is intentionally not provided because replacing a live database file requires a controlled service shutdown.

Keep backups away from the server. Built-in backups do not implement off-site replication, retention, encryption-at-rest of the whole archive, or backup scheduling.
