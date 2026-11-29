# The HTTP API

The contract is [`api/openapi.yaml`](../api/openapi.yaml) (OpenAPI 3.0); a test fails if it and the routes drift
apart. This page is the tour.

## Conventions

* **Versioned.** Everything a UI calls is under `/api/v1` and changes only compatibly. `/auth/*` (browser redirects
  and the sign-in form post) and `/editor/*` (called by the editor server) are outside the version.
* **Names.** Every file call names the connected server and the drive: `?acct=<backend id>&drive=<drive id>` and, for
  most, `&path=/absolute/path`. Get them from `/api/v1/me` and `/api/v1/drives`.
* **Session.** Cookie `odraz_session` (HttpOnly, SameSite=Lax, `Secure` on https), set at sign-in.
* **CSRF.** Every request that changes anything needs the header `X-Requested-With: odraz`. A browser cannot add it to a
  cross-site form post. Reads do not need it.
* **Errors.** JSON `{"error": "text for people", "code": "machine_readable"}` with a fitting status:

| code | status | |
|---|---|---|
| `auth` | 401 | not signed in, or the server refused the credentials |
| `permission` | 403 | |
| `not_found` | 404 | |
| `exists`, `not_empty` | 409 | target exists / folder not empty |
| `invalid_path` | 400 | bad path or parameters |
| `too_large` | 413 | over the upload limit |
| `rate_limited` | 429 | with `Retry-After: 60` |
| `unsupported` | 501 | the server cannot do it (for example video thumbnails on OpenCloud) |
| `blocked_by_proxy` | 502 | a proxy or login gateway answered instead of the server |
| `no_target` | 409 | no S3 target is connected |
| `target_blocked` | 400 | the target's address is not allowed |
| `target_auth` | 422 | the target refused the keys (the user is still signed in) |
| `target_error` | 502 | the target failed in another way |
| `not_media` | 415 | only photos and videos are archived |
| `source_changed` | 409 | the file changed while it was archived; it was kept |
| `not_verified` | 502 | a copy could not be verified; what it was made from was kept |
| `wrong_target` | 409 | the item is in another target than the connected one |
| `file_gone` | 409 | a delete with `keepsFile` found no such file: nothing was deleted |
| `bad_record` | 422 | a record, id or thumbnail that cannot be used |
| `manifest` | 409 | the drive's manifest cannot be read |
| `busy` | 429 | too many unfinished jobs |
| `cancelled` | | a job item that was stopped |
| `timed_out` | | a job item that took too long and was stopped |

## A tour

```sh
# 1. sign in to a server (app password / app token); the cookie goes in the jar
curl -c jar -X POST localhost:8080/auth/apptoken -H 'X-Requested-With: odraz' -H 'Content-Type: application/json' \
  -d '{"backend":"nextcloud","username":"alice","token":"abcde-fghij-..."}'

# 2. who and what is connected
curl -b jar localhost:8080/api/v1/me
# 3. the drives (with quota), merged across every connected server
curl -b jar localhost:8080/api/v1/drives
# 4. list a folder
curl -b jar 'localhost:8080/api/v1/list?acct=nextcloud&drive=personal&path=/'
# 5. upload (raw bytes), download (a range), delete
curl -b jar -X PUT -H 'X-Requested-With: odraz' --data-binary @notes.txt \
  'localhost:8080/api/v1/file?acct=nextcloud&drive=personal&path=/Documents/notes.txt&overwrite=1'
curl -b jar -H 'Range: bytes=0-99' 'localhost:8080/api/v1/file?acct=nextcloud&drive=personal&path=/Documents/notes.txt'
curl -b jar -X DELETE -H 'X-Requested-With: odraz' 'localhost:8080/api/v1/entry?acct=nextcloud&drive=personal&path=/Documents/notes.txt'
```

## Routes

| | |
|---|---|
| `GET /api/v1/me` | backends and which are connected (works without a session) |
| `GET /api/v1/drives` | drives of all connected servers with `kind` (`personal`, `project`, `shared`, `other`), `readOnly`, `used`/`total` |
| `GET /api/v1/list` | direct children of a folder |
| `GET /api/v1/file` | download; single `Range`; `inline=1` shows images, text, JSON, CSS/JS, HTML and mp4/webm/ogg video in the browser instead of downloading (HTML and SVG are sandboxed so they cannot run in the gateway's origin); every other type is always a download |
| `PUT /api/v1/file` | upload, body = the bytes; creates parents; `overwrite=1` to replace |
| `GET /api/v1/thumb` | server-rendered thumbnail, `size` 16 to 1024 |
| `GET /api/v1/zip` | `item=acct\|drive\|path` repeated (max 500): streamed zip, items may come from different servers |
| `GET /api/v1/avatar` | the user's picture on one server |
| `POST /api/v1/mkdir`, `move`, `copy` | `move`/`copy` take `from`, `to`, and `toAcct`/`toDrive` to cross drives or servers (streamed through the gateway: slower, not atomic) |
| `DELETE /api/v1/entry` | `recursive=1` for folders |
| `GET /api/v1/photos`, `/photos/config`, `PUT/DELETE /photos/folder` | the Photos section ([manifest.md](manifest.md)) |
| `GET/PUT/DELETE /api/v1/archive/target`, `POST /archive/target/check` | the S3 bucket to archive to ([below](#the-archive)) |
| `POST/GET /api/v1/archive/jobs`, `GET/DELETE /archive/jobs/{id}` | archive, restore, delete for good, rescan |
| `GET /api/v1/archive/items`, `/archive/thumb` | what is archived, and its thumbnails |
| `GET/PUT/DELETE /api/v1/editor`, `POST /editor/check`, `POST/GET /editor/session` | the document editor ([editor.md](editor.md)) |
| `GET /healthz` | liveness |
| `POST /auth/apptoken`, `/auth/disconnect`, `/auth/logout`, `GET /auth/login`, `/auth/callback` | signing in and out ([building-a-ui.md](building-a-ui.md)) |
| `POST /auth/demo` | only if the embedding program installed a demo login hook; absent from `odraz-gateway` |

## The archive

Photos and videos on a **personal** drive can be moved to an S3 bucket the user owns, leaving a record and a thumbnail
on the drive. The rules are those of the [archive-companion](https://github.com/odrazdotxyz/archive-companion/blob/main/docs/format.md)
library: an original is removed only after its copy has been verified and recorded.

```sh
H='X-Requested-With: odraz'
# 1. connect a bucket (the keys stay in the session; they are never returned)
curl -b jar -X PUT -H "$H" localhost:8080/api/v1/archive/target \
  -d '{"endpoint":"https://s3.eu-central-003.backblazeb2.com","region":"eu-central-003","bucket":"my-archive","accessKeyId":"...","secretAccessKey":"..."}'
# 2. archive: a job, answered at once with 202
curl -b jar -X POST -H "$H" localhost:8080/api/v1/archive/jobs \
  -d '{"kind":"archive","items":[{"acct":"nextcloud","drive":"personal","path":"/Pictures/IMG_1.jpg"}]}'
# 3. poll it, then look at the archive (no target needed for this)
curl -b jar localhost:8080/api/v1/archive/jobs/<id>
curl -b jar localhost:8080/api/v1/archive/items
```

* **Jobs** go on when the page is closed. Each item has its own state; one that fails does not stop the others. Poll
  every second or so while a job is `queued` or `running`. Finished jobs are forgotten after an hour.
* A job ends with the session, with a change or removal of the target, with the disconnection of a server it works on,
  and with a restart of the gateway. Running the same request again finishes the work.
* **Limits:** 500 items and 16 MiB per request; 4 unfinished jobs per user, however many sessions (queue larger
  selections in the page); thumbnails of at most 2 MiB (about 33% more as base64), 32 MiB of them waiting per user.
  For everyone together: 100 unfinished jobs and 128 MiB of thumbnails. Beyond any of these, `busy`. A stage of an
  item that takes longer than 10 minutes plus its size at 256 KiB/s (a rescan: 2 hours) is stopped (`timed_out`). Send a `thumbnail` for videos: the gateway decodes none.
* In the item list, `errors` has one message per server, naming each drive that could not be read.
* `restore` never overwrites: its result gives the path used. The copy in the bucket **stays**, as a backup
  (`copyKept` is always true and `keepCopy` is ignored; both are deprecated), and the
  item stays listed with `onServer` true and `serverPath` while that file is unchanged. Archiving it again then
  uploads nothing.
* `delete` is for good: every version of the object is removed. It never touches a file on the server. Confirm with the
  user first: with `onServer` false the copy is the only one. If you told the user that the file stays, send
  `"keepsFile": true`: the file is read first, and should it not be there with the item's content by then, the item
  fails with `file_gone` and nothing is deleted.
* Deleted originals stay in the storage server's trash bin, so no space is freed until that is emptied.

## Vendor differences you will meet

The gateway hides most of them. A few leak through as `unsupported` or empty results: OpenCloud has no video
thumbnails (answer 501) and a user without a profile picture gets 404 from `/avatar`; Nextcloud's avatars always
exist (initials), quota changes can take minutes to show, and its Team folders appear as `project` drives.
