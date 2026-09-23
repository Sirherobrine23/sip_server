# VoIP test service

Public VoIP test service for the EN75xx/EN752x FXS drivers.  The public SIP
registrar/proxy is OpenSIPS; media crosses RTPengine; Asterisk is an internal
application server only.  User ownership comes from Gitea.

## Addressing

Each Gitea account owns a deterministic namespace:

```
11 + <Gitea user ID padded to 9 digits> + <slot 00..99>
```

For Gitea UID `42`, the range is `1100000004200` through
`1100000004299`.  The default quota is 5 numbers and administrators can change
it from the web UI up to 100.

## Database isolation

There is **one PostgreSQL container** (`db`) and two databases:

- `gitea`: existing Gitea database;
- `voip`: OpenSIPS + management tables.

`voip-db-init` creates two roles:

- `voip`: owner of the `voip` database;
- `voip_gitea_ro`: read-only access only to the Gitea identity columns needed
  by the sync job.  It cannot read Gitea password/hash columns.

No PostgreSQL port is published by this compose file.

## Public ports

Open on the host/firewall:

- TCP 80/443: nginx / web portal;
- TCP 5061: SIP over TLS / OpenSIPS;
- UDP 5060: SIP/UDP compatibility for stock embedded firmware;
- UDP 20000-29999: RTPengine media.

Asterisk, PostgreSQL, RTPengine control port and the VoIP API are not published
to the Internet.

## OpenSIPS image

The OpenSIPS container is built from Debian Trixie and installs OpenSIPS
`3.6.9-1` plus the PostgreSQL/TLS modules from the same official OpenSIPS APT
repository and exact revision. This deliberately avoids mixing a stale prebuilt
OpenSIPS image with newer module packages. The SQL schema remains owned by the
`voip-db-init` service, so the OpenSIPS database-schema package is not needed in
the runtime image.

## First setup

1. Create DNS A/AAAA records for:

   - `sip.sirherobrine23.com.br`
   - `voip.sirherobrine23.com.br`

   The existing wildcard TLS certificate in the `ssl` volume must cover both.

2. Create an OAuth2 application in Gitea.  Callback URL:

   ```
   https://voip.sirherobrine23.com.br/oauth/callback
   ```

3. Edit the root `.env` and set at least:

   ```ini
   VOIP_PUBLIC_IP=<public IPv4 of the Docker host>
   VOIP_GITEA_OAUTH_CLIENT_ID=<Gitea OAuth client id>
   VOIP_GITEA_OAUTH_CLIENT_SECRET=<Gitea OAuth client secret>
   VOIP_ADMIN_GITEA_IDS=<comma-separated numeric Gitea user IDs>
   ```

   Random database passwords have already been generated in the returned tree.
   Replace them if desired before the first deployment.  Keep the VoIP DB
   passwords URL-safe unless you percent-encode them in the connection URLs.

4. Build and start:

   ```sh
   docker compose build opensips rtpengine asterisk voip-api
   docker compose up -d db voip-db-init rtpengine asterisk opensips voip-api nginx
   ```

5. Check:

   ```sh
   docker compose ps
   docker compose logs --tail=100 voip-db-init opensips rtpengine voip-api asterisk
   ```

6. Open `https://voip.sirherobrine23.com.br`, authenticate with Gitea and create
   a number.  The SIP password is shown exactly once.  Only SIP Digest hashes
   are stored in PostgreSQL; resetting the password invalidates active contacts.

## Gitea synchronization

`voip-api` reads `id`, `name`, `is_active` and `prohibit_login` from the Gitea
database through the read-only role every `VOIP_SYNC_INTERVAL` (30 seconds by
default).  A disabled/prohibited/deleted Gitea account loses its OpenSIPS auth
rows and current registrations automatically.

The administrative page is `/admin`.  Access is controlled by numeric Gitea IDs
from `VOIP_ADMIN_GITEA_IDS`; it is public over HTTPS but still requires a valid
Gitea OAuth session.

## SIP / EN75xx client

See `openwrt/pjsip.conf.sample` and `openwrt/extensions.conf.sample`.
Replace `NUMBER` and `SECRET` with the credentials issued by the portal, then map
that number to an `EN75XX/N` line in the local Asterisk dialplan.

The sample uses SIP/TLS plus SDES-SRTP by default. The embedded Asterisk image
therefore needs `res_srtp`/libsrtp. During an early driver bring-up, an endpoint
that lacks `res_srtp` can temporarily use `media_encryption=no`; RTPengine still
anchors that media, but it is not encrypted on the Internet-facing leg.

Internal application extensions routed to the non-public Asterisk container:

- `600`: audio echo;
- `601`: tone test;
- `602`: DTMF collection/readback;
- `603`: interactive Radio Garden live-radio test;
- `604..609`: reserved.

### Radio Garden test (`603`)

Extension `603` is backed by the `voip-api` service through Asterisk
AudioSocket. The API keeps a persistent Radio Garden catalog in PostgreSQL.
Each station receives a stable numeric local ID which can be entered from a
telephone keypad. One enabled station is marked as the default.

When a call reaches `603`, Asterisk generates a UUID and connects the channel to
`voip-api:9019` using `AudioSocket()`. The API immediately starts the default
station, launches `ffmpeg` to decode the Radio Garden stream to 8 kHz mono signed
linear PCM, and sends it back on the same AudioSocket connection. AudioSocket
also carries DTMF frames, so station selection does not require leaving the audio
application.

DTMF controls:

- enter a numeric station ID and press `#` to switch immediately;
- alternatively, stop typing for 1.5 seconds and the accumulated ID is applied;
- `*` clears the input and returns to the configured default station;
- hanging up terminates the per-call `ffmpeg` process.

The authenticated portal exposes `/radios` (and JSON `/api/radios`) with the
current ID/name/location mapping. Administrators use `/admin/radios` to search
and import Radio Garden results, enable/disable entries, delete entries, and set
the default station. On an empty database the API attempts to seed up to ten
results using `VOIP_RADIO_SEED_QUERY` (default: `São Paulo`) and marks the first
enabled result as default.

The AudioSocket listener is private to the Docker network and by default accepts
only `10.4.0.25/32`, the central Asterisk container. Radio Garden's API is
unofficial/undocumented and may change; this remains a lab/test feature.

## Web click-to-call and user directory

The authenticated portal lists enabled numbers grouped by Gitea user and their
current online/offline registration state.  A user with at least one online
number can select it as the source and click **Ligar** on another online number.
Asterisk first calls the selected source phone; after it is answered, Asterisk
dials the destination through OpenSIPS and bridges the two legs.

Each owned online number also has a **Testar telefone** button.  It originates a
call to that phone and starts Asterisk's `Echo()` application after answer.

The web API talks to Asterisk over AMI on the private Docker network only.  AMI
is not published on the host, is ACL-restricted to the `voip-api` container,
and the account has only the `originate` write privilege.  The portal validates
that the source belongs to the logged-in user, both endpoints are online, and
limits successful web-originated calls to five per minute per user.

The portal UI is available in **pt-BR** and **en-US**. On the first visit it
selects a language from the browser `Accept-Language` header (falling back to
pt-BR), and the PT-BR / EN-US switch in the page header stores the preference
in the `voip_lang` cookie for subsequent pages and sessions.

## Security model

- SIP/TLS on 5061 remains available; UDP/5060 is also enabled for stock firmware compatibility in this lab deployment.
- OpenSIPS applies Pike and request/account rate limits before registration or
  call routing.
- Caller identity must equal the authenticated SIP username.
- Asterisk is not an Internet registrar and has no host ports.
- RTPengine's NG control port is Docker-internal only.
- SIP plaintext passwords are never persisted; the UI reveals a newly generated
  password only at create/reset time.
- Web sessions are random bearer cookies; only SHA-256 hashes of session tokens
  are stored in the database.

For a public deployment, firewall the host so the only additional VoIP ingress
is TCP/5061 and UDP/20000-29999, and keep Docker/SSH administration separately
hardened.

## Rebuilding OpenSIPS after an image/package change

If a previous OpenSIPS image was partially built, force only that service to be
rebuilt before bringing the stack up again:

```sh
docker compose build --no-cache opensips
docker compose up -d --build
```

The OpenSIPS entrypoint validates the generated configuration with `opensips -C`
before starting. A missing certificate or an invalid OpenSIPS configuration now
causes a direct, readable container log instead of a restart loop with a generic
error.

## ARM64 / AArch64

The official OpenSIPS APT repository currently publishes amd64 packages only.
The `voip/opensips/Dockerfile` therefore builds the pinned OpenSIPS release from
the upstream source tarball. The build is native and multi-architecture: on an
ARM64 Docker host it produces an AArch64 OpenSIPS binary, while amd64 hosts build
x86-64. RTPengine continues to use Debian Trixie's package, which is available
for ARM64.


## RTPengine and Docker networking

RTPengine intentionally uses `network_mode: host`. Do not replace this with a
Docker `ports: 20000-29999:20000-29999/udp` mapping: Docker expands large port
ranges into many NAT/proxy entries and can consume large amounts of host memory.
The NG control socket listens only on `10.4.0.1:22222`; media binds directly on
the host and advertises `VOIP_PUBLIC_IP`. If the public address is NATed, the
entrypoint auto-detects the host's outbound IPv4. Override with
`RTPENGINE_EXTERNAL_BIND_IP` when necessary.

## OpenWrt configuration bundle

Each owned number has an **OpenWrt** action in the authenticated portal. The
page lets the user select the EN75xx FXS line, SIP transport (UDP/5060 or
TLS/5061) and tone country, then downloads a per-number `.tar.gz` containing:

- `pjsip.conf`;
- `extensions.conf`;
- `en75xx.conf`;
- `indications.conf.fragment`;
- `README.txt`.

The SIP secret is optional. If omitted, `pjsip.conf` contains `CHANGE_ME`. If a
secret is supplied, the API verifies it against the stored SIP Digest HA1 before
including it in the download; the plaintext is not written to the database or
audit log. The create/reset credential page can also download a ready bundle
immediately while the newly generated secret is still visible.

Generated bundles use `9600` for a local EN75xx/PCM echo test and leave `600`
for the server-side echo test. `indications.conf.fragment` is intentionally a
fragment: merge its `country = ...` setting into the existing Asterisk file so
the distribution's tone-zone definitions are not overwritten.
