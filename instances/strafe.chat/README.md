# Official strafe.chat instance

This overlay is used only by the official instance. The normal Caddyfile and Compose
configuration keep serving other operators' web clients at their domain root.

- `strafe.chat/`: the static export from `StrafeChat/strafe_chat`.
- `/app`: opens the web client at `/friends`; existing room, invite, auth and docs paths
  are served by the web container. `STRAFE_APP_HOME_PATH=/friends` keeps sign-in,
  registration and SSO from returning to the landing page. Other instances retain `/`.
  No client base-path change is required.
- `app.strafe.chat/`: temporary redirect to `strafe.chat/app`, with query strings preserved.
  Other page paths redirect unchanged to the main domain.
- Both origins retain API, gateway, CDN, LiveKit, push and federation discovery routes.
  `DOMAIN=app.strafe.chat` remains the federation identity; changing it would rename
  accounts and their Olm identity namespace. Public profiles use the hostname of `services.web.url`, and `INSTANCE_NAME=strafe.chat`
  names the official account and mail. Public service URLs also use strafe.chat. The
  app.strafe.chat federation namespace stays intact for existing peers and encryption
  keys; this is not an account identity migration.
- Existing browser keys/session storage remain under app.strafe.chat. A person who needs
  to create a backup there can visit `https://app.strafe.chat/?legacy=1`; this opts that
  browser into the old UI for one week. Nothing transfers private keys through Caddy.
  Sign into the new origin and restore with the recovery code/passphrase. Passkeys created
  for app.strafe.chat must be registered again for strafe.chat after signing in with the
  account password and another enrolled second factor or recovery code.

## Installation

1. Build the landing repository (`npm ci && npm run build`) and copy `out/` into
   `instances/strafe.chat/site/` (not committed).
2. Keep `DOMAIN=app.strafe.chat` in `.env`. Set `docker-compose.override.yml` to a symlink
   to `instances/strafe.chat/compose.override.yml`, after merging any existing local override.
   Compose then loads it on every normal `docker compose` / `update.sh` invocation.
3. Validate the Caddyfile and effective Compose configuration, then recreate only `web`,
   `equinox-api`, `equinox-stargate` and `caddy` with `--no-deps` (no migrations).
4. Point strafe.chat (and www when used) to this Caddy host. The Cloudflare Origin
   certificate must cover all three names; authenticated origin pulls remain enabled.
5. Verify the landing, `/app`, `/login`, `/api/`, discovery, redirect paths/queries,
   gateway handshakes and old service endpoints before considering the cutover complete.

Redirects are temporary during the cutover so a browser does not permanently cache an
incorrect destination if DNS has to be rolled back. After the cutover is established,
these can become permanent redirects.

Rollback: remove the override symlink, recreate the four services without it, and restore
any changed DNS records. Keep the previous landing export until validation finishes.

During DNS preparation, the production host can use an ignored `staged.Caddyfile` and
a local `docker-compose.override.yml` that keep app.strafe.chat serving its UI and retain
its existing web/API configuration. The staged apex routes already serve the combined site.
After DNS points to Caddy and the apex routes pass public checks, replace that local file
with the symlink above and recreate the four services to activate canonical URLs and redirects.
