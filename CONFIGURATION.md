# Configuration Guide

For advanced setups, environments where a Web UI is undesirable, or fully automated deployments, you can configure `gPhotos2Immich` strictly via a `config.json` file.

If you don't use the Web UI, you can disable it entirely by setting the `DISABLE_WEBUI=true` environment variable. Every option below can also be edited from the built-in Web UI, which includes a connection test and live logs.

## Environment Variables

The `IMMICH_API_KEY` and `IMMICH_API_URL` environment variables override the corresponding `config.json` values at runtime. This is useful for key rotation: update the ENV var on your container and the next config read picks it up, even if a `config.json` with an older key exists. When neither ENV var is set, `config.json` is used unchanged. If neither the file nor the ENV vars provide credentials, the app waits for configuration via the Web UI (or exits if the Web UI is disabled).

### Log redaction

Logs are redacted by default. Immich API keys, per-account API keys, Google email addresses, ntfy tokens and access-bearing URL parameters (such as the share key in a Google Photos album URL) are replaced with `[REDACTED]`. This covers both the terminal output and the Web UI's live log view, so logs can be shared without editing them first.

Set `LOG_SECRETS=show` to keep full values in the logs while debugging. Any other value (or leaving the variable unset) keeps redaction enabled. Do not leave `LOG_SECRETS=show` enabled on a shared system.

## API Permissions

Your Immich API key needs these permissions (or use "All" for simplicity):

`asset.read` · `asset.upload` · `asset.update` · `album.create` · `album.read` · `album.update` · `albumAsset.create` · `user.read`

## Example `config.json`

```json
{
  "apiURL": "http://your-immich-ip:2283/api",
  "defaultImportAccount": "lotte",
  "defaultGoogleAccount": "lotte",
  "debug": false,
  "workers": 4,
  "albumWorkers": 3,
  "strictMetadata": false,
  "skipVideos": false,
  "dedupMode": "safe",
  "updateExistingMetadata": false,
  "uiMode": "advanced",
  "accounts": [
    {
      "id": "lotte",
      "name": "Lotte",
      "immichUserId": "immich-user-uuid",
      "immichApiKey": "immich-api-key-for-lotte",
      "googleEmail": "lotte@gmail.com",
      "webCookiesFile": "./data/lotte-cookies.txt"
    }
  ],
  "googleUpload": {
    "enabled": false,
    "strictAccountMatching": false
  },
  "notifications": {
    "immich": false,
    "immichAccountId": "",
    "onSyncFailed": false,
    "onImportComplete": false,
    "onUploadComplete": false,
    "ntfy": {
      "enabled": false,
      "url": "https://ntfy.sh",
      "topic": "",
      "token": "",
      "priority": "default",
      "onSyncFailed": false,
      "onImportComplete": false,
      "onUploadComplete": false
    }
  },
  "googlePhotos": [
    {
      "url": "https://photos.app.goo.gl/YourAlbumLink1",
      "albumName": "Vacation 2023",
      "syncInterval": "12h",
      "uploadToGoogle": false
    },
    {
      "url": "https://photos.app.goo.gl/ExistingAlbumLink",
      "immichAlbumId": "existing-album-uuid",
      "syncInterval": "1h",
      "uploadToGoogle": false
    }
  ]
}
```

`apiKey` is a legacy internal mirror kept for older installations. New configurations should define accounts and the two defaults instead.

## Options

Settings in the Web UI save automatically as you change them. The top bar shows **Saving**, **Saved**, or **Could not save**. Ordinary settings are applied to the running sync immediately. Changing the default import account, the Immich URL, the data directory, the Google uploader paths, or the parallel upload count restarts the application so the connection is rebuilt.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `apiURL` | string | none | Immich API URL, e.g. `http://localhost:2283/api` (required). |
| `defaultImportAccount` | string | first account with a key | Account id that owns new imports and provides the Immich connection. |
| `defaultGoogleAccount` | string | first account with Google | Account id used when a photo's Immich owner has no linked Google account. |
| `apiKey` | string | none | Legacy internal mirror of the default import account's key. Do not set it by hand. |
| `debug` | bool | `false` | Enable verbose debug logging. When disabled, displays clean progress bars with speed and ETA. |
| `workers` | int | `1` | Number of concurrent download/upload workers **per album**. Controls how many photos within a single album are downloaded and uploaded in parallel. Higher values speed up large albums but use more bandwidth and memory. |
| `albumWorkers` | int | `1` | Number of albums processed **concurrently**. Controls how many albums are synced at the same time. Useful when you have many albums configured and want to process several in parallel. |
| `strictMetadata` | bool | `false` | Skip items with missing/invalid dates instead of uploading with current date. Skipped URLs are logged for manual review. |
| `skipVideos` | bool | `false` | Skip all video items entirely. Useful if you only want photos. |
| `dedupMode` | string | `safe` | How the persistent dedup state is reconciled with Immich. See [Dedup modes](#dedup-modes). |
| `updateExistingMetadata` | bool | `false` | Backfill the photographer/source-album description on assets that already exist in Immich. User-edited descriptions are left untouched. |
| `uiMode` | string | `standard` | Interface mode: `simple`, `standard`, or `advanced`. It only changes which Web UI sections are shown. A config with `accounts` opens in `advanced` when `uiMode` is empty. |
| `accounts` | array | `[]` | Immich user to Google account mappings. See [Accounts and routing](#accounts-and-routing). |
| `googleUpload.enabled` | bool | `false` | Master switch for the optional Immich → Google Photos direction. Each album also needs its own `uploadToGoogle` switch. |
| `googleUpload.gotohpBinary` | string | `gotohp-cli` | Path to the pinned `gotohp-cli` binary. The Docker image ships `/app/gotohp-cli`. |
| `googleUpload.gotohpConfig` | string | `./data/gotohp.config` | Private file where `gotohp-cli` stores the Google credential. Mode 0600. |
| `googleUpload.webCookiesFile` | string | `./data/gphotos-web-cookies.txt` | Optional private cookies.txt for the photos.google.com browser session. Needed only for albums you do not own. Mode 0600. |
| `googleUpload.storageMode` | string | `quota` | `quota` counts uploads against Google storage. `unlimited` uses the unofficial mobile-API behaviour and is off by default. |
| `googleUpload.quality` | string | `original` | `original` or `saver`. |
| `googleUpload.skipLivePhotos` | bool | `false` | Upload only the still of a Live Photo instead of the linked still + video pair. |
| `googleUpload.reuploadDeleted` | bool | `false` | Off by default, so deleting a photo in Google Photos is respected. When on, each run checks the target album and uploads items that are no longer there. Requires a browser session. |
| `googleUpload.threads` | int | `1` | Concurrent uploads. Keep at 1 unless uploads are slow. |
| `googleUpload.strictAccountMatching` | bool | `false` | When on, Immich assets whose owner has no linked Google account are skipped. When off, they fall back to the default Google account. |
| `googleUpload.maxRetries` | int | `3` | Reserved. A failed asset is retried on the next scheduled run. |
| `googleUpload.autoUpdate` | bool | `false` | Reserved. Updating the pinned binary is done through the app image, not at runtime. |
| `notifications.immich` | bool | `false` | Send notifications through Immich's admin notification API. |
| `notifications.immichAccountId` | string | empty | Account mapping id or Immich user id whose API key sends the notification. Empty uses the default import account. |
| `notifications.onSyncFailed` | bool | `false` | Notify when an album cannot be read or an item fails. |
| `notifications.onImportComplete` | bool | `false` | Notify when new photos were imported into Immich. |
| `notifications.onUploadComplete` | bool | `false` | Notify when an Immich album finished uploading to Google Photos. |
| `notifications.ntfy.enabled` | bool | `false` | Send notifications through ntfy as an independent second channel. |
| `notifications.ntfy.url` | string | `https://ntfy.sh` | ntfy server base URL. |
| `notifications.ntfy.topic` | string | none | ntfy topic. Required when ntfy is enabled. |
| `notifications.ntfy.token` | string | none | Optional bearer token for a protected ntfy server. Stored in `config.json`; keep the data directory private. |
| `notifications.ntfy.priority` | string | `default` | `min`, `low`, `default`, `high`, `urgent`, `max`, or `1`–`5`. |
| `notifications.ntfy.onSyncFailed` | bool | `false` | Notify through ntfy when a sync fails. |
| `notifications.ntfy.onImportComplete` | bool | `false` | Notify through ntfy when an import finishes. |
| `notifications.ntfy.onUploadComplete` | bool | `false` | Notify through ntfy when an Immich album finished uploading to Google Photos. |

## Dedup modes

The app keeps a persistent map of Google Photos item IDs to Immich asset IDs in `data/sync-state.json`. `dedupMode` controls what happens when that map points at an asset that no longer exists in Immich.

| Mode | Deleted by you | Replaced by immich-compressor | Best for |
| --- | --- | --- | --- |
| `safe` (default) | Stays deleted; the app does not re-upload it. | The compressed replacement is found by its `gp_<id>` filename and adopted automatically, so the original is not downloaded again. | Most users. Respects intentional deletions and compression. |
| `repair` | Re-downloaded and uploaded again. | The compressed replacement is adopted first, so no duplicate is created. | Restoring photos you deleted by accident. |
| `fast` | The app trusts the local state without checking Immich. | Not detected; the old asset ID stays in the state. | Very large libraries where the verification search is too expensive. |

What about duplicates? Immich deduplicates uploaded bytes by SHA-1 checksum. When you delete a duplicate in Immich, `safe` mode does **not** bring it back. If the deleted asset was the app's copy and the original remains, the app treats the item as intentionally deleted and skips it. If you want the app to restore anything missing, use `repair`.

If you compress originals with a tool such as [immich-compressor](https://github.com/Navilois/immich-compressor), the compressed asset gets a new Immich ID and a filename like `gp_<id>.cmp.jpg`. `safe` and `repair` both recognise that filename and adopt the new ID, so the original is not re-downloaded.

## Album Options

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `googlePhotos[].url` | string | none | Google Photos shared album link (required). |
| `googlePhotos[].albumName` | string | auto-detected | Optional override for the Immich album name. If omitted, the Google album title is used. |
| `googlePhotos[].syncInterval` | string | `24h` | How often to re-check this album (e.g. `12h`, `60m`, `1h30m`). |
| `googlePhotos[].immichAlbumId` | string | auto-matched | Existing Immich album id. The Web UI selects an exact title match automatically. Leave empty to create the album on the first import when the Google album has photos. |
| `googlePhotos[].immichAccountId` | string | default import account | Advanced import owner. Use the account `id` or its Immich user UUID. Empty uses the default import account. |
| `googlePhotos[].uploadToGoogle` | bool | `false` | Upload new assets from the linked Immich album back to this shared Google Photos album. |
| `googlePhotos[].upload.storageMode` | string | inherited | Per-album override for `quota` or `unlimited`. |
| `googlePhotos[].upload.quality` | string | inherited | Per-album override for `original` or `saver`. |
| `googlePhotos[].upload.skipLivePhotos` | bool | inherited | Per-album override for Live Photo handling. |

## Google Photos upload

The upload feature is optional and per album. It uses the pinned [`gotohp`](https://github.com/xob0t/gotohp) CLI and the reverse-engineered Google Photos mobile API.

Google credentials and browser cookies are managed per account under **Accounts & Users**. Open the account, choose **Edit account**, and replace the Google credential or browser cookies. The default Google account uploads when the Immich owner has no linked Google account.

- A Google credential is optional. Without it, the account can still import and receive notifications, but cannot upload to Google Photos.
- Browser cookies are optional. They are only needed for shared albums someone else owns and for private album imports. Albums you own upload without cookies.
- Immich v3 removed album assets from its album response. The app reads album contents through `POST /search/metadata`, so uploads work on v3.

The fastest route to a Google credential is Google Embedded Setup:

1. Open `https://accounts.google.com/EmbeddedSetup`.
2. Sign in and click **I agree**. The page may keep loading, that is expected.
3. In DevTools, open Application or Storage, Cookies, `accounts.google.com`, and copy the `oauth_token` value.
4. Paste it into the account editor and save.

The credential is stored by `gotohp-cli` in `googleUpload.gotohpConfig` with mode 0600 and grants full access to that Google account. Prefer a dedicated account, and do not expose the Web UI without authentication.

There are two access routes, because Google's mobile API and its web app do not allow the same things:

- **Albums you own** use the account's Google credential. The album key is resolved from the public share URL and the upload is added with the mobile API.
- **Albums someone else owns and shared with you** use the browser cookies of the account that uploads the files. Add a Netscape `cookies.txt` for `photos.google.com` under that account, in **Browser cookies**; the default Google account is the usual one. The app uploads the files to your library, then adds them to the shared album through the web session. Without this session, a shared album cannot receive uploads.

Uploads read the original files from Immich, so the Immich API key used for the connection also needs the **Download assets** permission (`asset.download`). Without it Immich answers `403 Missing required permission: asset.download` and nothing can be uploaded. Imports and notifications keep working with a key that lacks it; add the permission only when you use the upload direction.

Browser cookies expire eventually. If **Verify mapping** or an upload reports that the session is expired, export the cookies again for that account. The session grants full access to the Google account, so keep the data directory private.

The upload direction also requires the Google album to be shared with you and **Collaborate** to be enabled. The album key is resolved from the public share URL and shown by **Verify mapping**. When a browser session is connected, verification also labels the album as owned or shared.

Live Photos are uploaded as a linked still + video pair by default. Set `skipLivePhotos` to upload only the still.

Deletions are never propagated. Removing a photo from Immich or Google Photos does not delete it on the other side.

### Unlimited storage

The optional `unlimited` storage mode makes the uploader identify as a Pixel phone. Google then stores the upload without charging your storage quota. This is an unofficial mobile-API behavior, not a Google feature. There are no known reports of accounts being banned for using it, but Google can change or enforce this at any time. The default is `quota`; enable `unlimited` only if you accept that risk.

## Accounts and routing

The Web UI shows three experience modes, stored in `uiMode`:

- `simple`: Overview, Connection, Albums, Accounts, and Logs. The Accounts page is read-only and shows only the default import account.
- `standard`: Adds sync behavior, deduplication, Google upload, private albums, notifications, and account management.
- `advanced`: Adds the per-album import owner and every setting.

The mode only controls which sections the interface shows. Accounts and settings created in another mode keep working in the background.

An account combines one Immich user with that user's Immich API key and, optionally, a Google Photos credential and browser cookies. The first account becomes the default import account and provides the Immich connection.

The Web UI stores two independent defaults:

- `defaultImportAccount`: owns new photos imported from shared albums and supplies the Immich connection.
- `defaultGoogleAccount`: uploads photos whose Immich owner has no linked Google account.

Changing the default import account restarts the app because the connection key changes. Changing the default Google account applies live.

### Account fields

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `accounts[].id` | string | Immich user id | Stable mapping id. Used by `googlePhotos[].immichAccountId`. |
| `accounts[].name` | string | Immich user name | Display name, for example `Lotte`. |
| `accounts[].immichUserId` | string | none | Immich user UUID. It is matched against each asset's `ownerId` (required). |
| `accounts[].immichApiKey` | string | none | Immich API key for this person. Required for imports and notifications as this person. |
| `accounts[].googleEmail` | string | none | Google account in `gotohp-cli` that uploads this person's photos. |
| `accounts[].webCookiesFile` | string | generated | Optional `cookies.txt` for shared albums and private imports. |
| `accounts[].isDefault` | bool | `false` | Legacy fallback flag. The Web UI now uses `defaultGoogleAccount`; the backend keeps this field in sync. |

A pasted `oauth_token` is stored by `gotohp-cli` in `googleUpload.gotohpConfig`, and a pasted `cookies.txt` is stored with mode 0600. The Web UI never shows those values again. Account Immich API keys live in `config.json`, so keep that file private.

Large media downloads stay in memory when they fit within the lower of the container/process RAM limit and currently available RAM, and automatically spill to temporary files under `<dataDir>/tmp` (cleaned up on startup and after each upload) only when needed to avoid OOM kills. Uploads to Immich stream from memory or disk without an overall 120-second timeout.

### Reset accounts

**Reset accounts** clears every account, Immich API key, Google credential, cookie file, notification target, ntfy token, and Immich album ID. Album URLs, names, and sync intervals stay. Reset removes the default and generated credential files; custom credential paths are disconnected and left on disk. The app returns to the first-run setup. Photos already imported into Immich are not deleted.

Use it when you want a clean configuration without deleting your album links one by one. The reset also turns off Google upload for every album, because no Google account remains.

### Why ownership matters

Immich assigns every imported asset to the owner of the API key that calls `POST /assets`. To import a shared album as your sister, use her Immich API key as the account for that album, or choose her under the album's Advanced **Import owner** control. The importer then uploads with her key and Immich records her as the owner.

In the other direction, the uploader reads each asset's `ownerId` and looks up the linked mapping. Photos owned by your sister upload with her Google account, and photos you own upload with yours. Set `googleUpload.strictAccountMatching` to skip owners without a mapping. When it is off, unmapped owners fall back to the default Google account.

## Notifications

Notifications are optional. Two independent channels are available:

- **Immich** sends a notification through the admin notification API. Choose the default import account or another linked account with an Immich API key. That account's key is used, and the notification appears in that person's Immich account. The key needs `notification.create`, which Immich currently grants to admin keys with all permissions.
- **ntfy** posts to `notifications.ntfy.url` and `notifications.ntfy.topic`. Use `https://ntfy.sh` or your own server, and add a bearer token if the topic is protected.

Each channel has its own event switches. If one channel fails, the other still sends, and a failed notification never interrupts a sync. The **Send test notification** button reports the exact error for the chosen channel.

Everything is configured under **Notifications** in the Web UI. The Immich target list only offers accounts with a working Immich API key. ntfy settings and the access token are stored in `config.json`, so keep the data directory private.

## Private album import (experimental)

Private albums are the albums in your own Google Photos account. They use the browser cookies of the default import account: open **Accounts & Users**, edit that account, and add a `cookies.txt` for `photos.google.com` under **Browser cookies**. The file is stored at the account's `webCookiesFile` with mode 0600.

Open **Private albums**, choose an album, pick an existing Immich album or create a new one, and press **Import**. The importer downloads the original files, skips items it already imported, and shows progress on the same page. It is manual only, has no schedule, and does not propagate deletions.

Limitations: Live Photo motion is imported as the still only. If Google asks for a fresh browser session, export the cookies again and reconnect. The feature is experimental.

## Web API Endpoints

When the Web UI is enabled, the embedded server provides the following endpoints:

| Endpoint | Method | Description |
| --- | --- | --- |
| `/api/sync` | `POST` / `GET` | Trigger an immediate sync run of all configured albums outside their normal sync interval. Returns `{"status":"ok","message":"Sync triggered"}`. |
| `/sync_now` | `POST` / `GET` | Alias for `/api/sync`, convenient for Home Assistant buttons or curl commands. |
| `/api/status` | `GET` | Return current album synchronization progress, Immich connection status, and `lastRun`/`nextRun` timestamps. |
| `/sync/status` | `GET` | Alias for `/api/status`. |
| `/api/logs` | `GET` | Return the latest raw application logs. |
| `/api/activity` | `GET` | Return the structured activity snapshot used by the dashboard. |
| `/api/live` | `GET` | Server-Sent Events stream with activity snapshots and structured events. |
| `/api/config` | `GET` / `POST` | Retrieve or update the application configuration. |
| `/api/immich/users` | `GET` | List Immich users for the account wizard dropdown. |
| `/api/accounts` | `GET` / `POST` / `DELETE` | Read accounts plus the two defaults; save one account; or delete one by `?id=<id>` or `{"id":"..."}`. |
| `/api/accounts/reset` | `POST` | Remove all accounts, credentials, notification target, ntfy token, and Immich album IDs while keeping album URLs and intervals. |
| `/api/setup/account` | `POST` | Create the first account when the app is not running yet, for example after a reset. Body `{"apiURL","name","immichApiKey"}`. |
| `/api/primary-profile` | `POST` | Legacy compatibility endpoint. Prefer `/api/accounts`. |
| `/api/notifications/test` | `POST` | Send one test notification through `immich` (default) or `ntfy`, using `{"channel":"ntfy"}`. |
| `/api/google/account` | `GET` / `POST` / `DELETE` | Legacy gotohp credential endpoint. The Web UI now manages Google credentials through accounts. |
| `/api/google/web-session` | `GET` / `POST` / `DELETE` | Legacy browser-session endpoint. The Web UI now manages cookies through accounts. |
| `/api/google/albums` | `GET` | List Immich albums for automatic target matching and upload mapping. |
| `/api/google/verify` | `POST` | Resolve a share URL, return its title and item count, and classify the album as owned or shared. |
| `/api/google/upload` | `POST` | Run the Immich to Google Photos upload for one configured album. |
| `/api/google/private/albums` | `GET` | List private albums in the connected Google account. |
| `/api/google/private/import` | `POST` | Start importing one private album into Immich. |
| `/api/google/private/status` | `GET` | Return the private import job status. |
| `/api/google/private/cancel` | `POST` | Cancel the running private import. |
| `/api/timezone-repair` | `GET` | Return detection and repair status for existing Immich assets missing a Google Photos capture timezone. |
| `/api/timezone-repair/apply` | `POST` | Apply the opt-in timezone fix to detected existing Immich assets in the background. |
| `/api/timezone-repair/dismiss` | `POST` | Dismiss the Overview timezone repair prompt and persist the choice. |
| `/api/timezone-repair/cancel` | `POST` | Cancel a running timezone repair job. |
