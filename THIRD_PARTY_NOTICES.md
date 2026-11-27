# Third-party notices

## Code the gateway is built from

| Component | Licence | Notes |
|---|---|---|
| Go standard library | BSD-3-Clause | |
| [odraz-go-sdk](https://github.com/odrazdotxyz/odraz-go-sdk) | Apache-2.0 | |
| [archive-companion](https://github.com/odrazdotxyz/archive-companion) | Apache-2.0 | |
| github.com/cespare/xxhash/v2 | MIT | |
| github.com/dustin/go-humanize | MIT | |
| github.com/google/uuid | BSD-3-Clause | |
| github.com/klauspost/compress | Apache-2.0, BSD-3-Clause | |
| github.com/klauspost/cpuid/v2 | MIT | |
| github.com/klauspost/crc32 | BSD-3-Clause | |
| github.com/minio/crc64nvme | Apache-2.0 | |
| github.com/minio/md5-simd | Apache-2.0 | |
| github.com/minio/minio-go/v7 | Apache-2.0 | |
| github.com/oklog/ulid/v2 | Apache-2.0 | |
| github.com/philhofer/fwd | MIT | |
| github.com/rs/xid | MIT | |
| github.com/rwcarlsen/goexif | BSD-2-Clause | |
| github.com/tinylib/msgp | MIT | |
| github.com/zeebo/xxh3 | BSD-2-Clause | |
| go.yaml.in/yaml/v3 | MIT | |
| golang.org/x/crypto | BSD-3-Clause | |
| golang.org/x/image | BSD-3-Clause | |
| golang.org/x/net | BSD-3-Clause | |
| golang.org/x/sys | BSD-3-Clause | |
| golang.org/x/text | BSD-3-Clause | |
| gopkg.in/ini.v1 | Apache-2.0 | |
| gopkg.in/yaml.v3 | MIT and Apache-2.0 | tests only (checks the OpenAPI file) |

Regenerate the list with `go run github.com/google/go-licenses@latest report ./cmd/odraz-gateway`.

## Fonts and brand assets in `examples/vanilla/assets`

| File | Licence |
|---|---|
| `Poppins-Regular.ttf`, `Poppins-SemiBold.ttf` | SIL Open Font License 1.1 (`OFL.txt`) |
| `odraz-*`, `odrive-*`, `ogram-*` logos, `favicon.*` | Odraz brand kit, **CC BY-ND 4.0** (Attribution-NoDerivatives): use them unmodified and credit "Odraz". Do not alter, recolour or crop them. (The tokens and the fonts are licensed separately, below.) A fork that wants its own look should replace them with its own artwork |
| `odraz.css` | design tokens from the brand kit's `tokens/`, **MIT** (© Odraz). Changed from the original: the Google Fonts `@import` is removed because the page serves Poppins itself. The MIT text is in the brand kit: https://github.com/odrazdotxyz/brand-kit/blob/main/tokens/LICENSE |

## Software the gateway talks to (not included)

The gateway does not bundle or modify any of these; it talks to them over HTTP.

* **OpenCloud** (Apache-2.0) and **Nextcloud** (AGPL-3.0): the storage servers.
* **ONLYOFFICE Docs Community Edition** (AGPL-3.0): the optional document editor, run by you as a separate service.
  Its licence terms apply to *you* when you run it (for example: modified versions offered over a network must publish
  their source; the Community Edition is intended for testing, personal use, development and small-scale deployments;
  white-labelling needs a commercial licence). Read them before offering an editor to others.
