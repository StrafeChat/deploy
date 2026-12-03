# Single sign-on

An instance can let people sign in with the operator's own identity provider (authentik,
Keycloak, Zitadel, Authelia, Entra ID, Google Workspace, Okta... anything that speaks OpenID
Connect) instead of, or as well as, a Strafe password. It is an instance setting: one provider
per instance, configured in `.env`, invisible to federation.

## Modes

| `SSO_MODE` | What people see |
| --- | --- |
| `off` (default) | Email and password, as always. |
| `optional` | A "Continue with ..." button above the password form. Both work. |
| `required` | The button only. The sign-in page sends people to the provider by itself (once per tab). Registration, "forgot password" and email changes are closed. **Instance administrators keep their password** (the first account, and anyone in `INSTANCE_ADMINS`), so a provider that is down or misconfigured can't lock you out. |

Bots, OAuth2 apps, webhooks and federation are unaffected by every mode. Switching to
`required` does not sign anyone out.

## Setting it up

1. At the provider, create an **OpenID Connect** client: confidential, authorization code
   flow, with this redirect URI (the only one, for the web, desktop and mobile apps alike):

   ```
   https://<DOMAIN>/auth/sso/callback
   ```

   Scopes: `openid email profile`. The provider must share a **verified email address**.
2. In `.env`:

   ```
   SSO_MODE=optional
   SSO_ISSUER=https://auth.example.org/application/o/strafe/
   SSO_CLIENT_ID=...
   SSO_CLIENT_SECRET=...
   SSO_BUTTON_LABEL=Continue with Acme
   ```

   `SSO_ISSUER` is the provider's issuer exactly as its
   `/.well-known/openid-configuration` says, trailing slash included when it has one.
3. `./update.sh` (or `docker compose up -d`). The API log says
   `provider discovered: <issuer>` when it can reach the provider. If it can't, the button
   still shows and sign-in answers "can't be reached right now" until it can; the API retries
   discovery on each attempt and logs why it failed.

The admin dashboard (`/admin`, Overview) shows the mode and the redirect URI.

### Other settings

| Variable | Default | Meaning |
| --- | --- | --- |
| `SSO_SCOPES` | `openid email profile` | Scopes requested. `openid` is always added. |
| `SSO_AUTO_REGISTER` | `true` | Someone's first sign-in creates an account: they pick a username (suggested from the provider) and give a date of birth. `false`: only accounts already linked can sign in this way. |
| `SSO_ALLOWED_EMAIL_DOMAINS` | empty (any) | Comma-separated. Only these domains (and their subdomains) may sign in or register through SSO. |
| `SSO_LINK_VERIFIED_EMAIL` | `false` | Link an existing account to a provider identity whose **verified** email matches it, without its password. See *Trust* below before turning this on. |
| `SSO_ASSUME_EMAIL_VERIFIED` | `false` | For providers that send an email but never an `email_verified` claim (Entra ID). You are vouching that the provider's addresses are real. |

The issuer must be `https://`; plain `http://` is accepted only for a provider on localhost
(development). Private network addresses are fine: the URL is your configuration, not
something a user typed.

### Provider notes

- **authentik**: Applications → Providers → OAuth2/OpenID Provider. Client type
  *Confidential*, redirect URI as above. The issuer is
  `https://<authentik>/application/o/<application slug>/` (with the slash).
- **Keycloak**: Clients → Create, *OpenID Connect*, Client authentication on, Standard flow.
  Issuer `https://<keycloak>/realms/<realm>`.
- **Zitadel**: Project → New application, *Web*, *Code* (with a client secret). Issuer
  `https://<instance>.zitadel.cloud` or your own domain.
- **Entra ID**: App registrations → New, platform *Web*, redirect URI as above; Certificates &
  secrets for the secret. Issuer `https://login.microsoftonline.com/<tenant id>/v2.0`. Entra
  sends no `email_verified`: set `SSO_ASSUME_EMAIL_VERIFIED=true` if your tenant's addresses
  are managed.
- **Google Workspace**: Google Cloud console → OAuth client, *Web application*. Issuer
  `https://accounts.google.com`; pair it with `SSO_ALLOWED_EMAIL_DOMAINS=<your domain>`, or any
  Google account can register.

## How people use it

- **New people** sign in with the provider and land on "Finish creating your account": a
  username and a date of birth, and the account exists. It has no password; the provider is
  how it signs in. Its email is the provider's, already verified.
- **People who already have an account** with the same email are asked to sign in with its
  password once; that links it. They can also link from Settings → Security → Single
  sign-on, and disconnect there while the account has a password (and the instance isn't
  `required`).
- **The account's own second factor still applies.** An authenticator app or recovery code
  set up in Strafe is asked for after the provider, as after a password. The provider's MFA is
  the provider's business.
- **Confirming something sensitive** (the encrypted-message backup, two-factor changes, email
  change, deleting the account) normally asks for the password. A linked account can confirm
  with the provider instead ("Continue with ...", which signs in there again), and an account
  without a password only can. That yields a five-minute confirmation the server accepts in
  the password's place.
- **Desktop app** sign-ins open the system browser; the callback page hands the result back to
  the app through a one-time listener on `127.0.0.1`, with no extra setup at the provider.
  The mobile app's support (the system's in-app browser, back through `strafe://auth/sso`)
  arrives in its next release; until then mobile users of an SSO-only instance sign in on
  the web or desktop.

## Trust

- **The provider can sign in as any linked account.** That is the point of SSO, and it is the
  same power you already hold as the operator of the server.
- **It cannot read end-to-end encrypted messages.** Those need the account's recovery code or
  one of its existing devices. A session the provider opens is a new, unverified device to
  everyone the person talks to.
- **`SSO_LINK_VERIFIED_EMAIL=true` extends that trust to accounts that were never linked**:
  anyone who can get an address into the provider can take over the Strafe account with that
  address. Only turn it on when the provider is yours and its addresses are managed. Off, a
  person proves the Strafe account with its password once.
- **Removing someone at the provider stops new sign-ins, not existing sessions.** Ban or delete
  the account in `/admin` as well. Deleting a banned account keeps its provider identity
  blocked, so the same person can't sign straight back up.
- **Every sign-in is bound to the device that started it.** The code the provider returns is
  useless without a secret that never leaves that app or browser tab, so a sign-in link
  phished out of someone can't land a session on another device.
- **Nothing from the provider is stored** except which identity (issuer + subject) belongs to
  which account (`sso_identities`, migration 059). Tokens are used once to read the identity
  and dropped; no groups, no profile.

## Under the hood

| Piece | Where |
| --- | --- |
| Configuration | `equinox/internal/config/sso.go` |
| Sign-in, linking, registration, step-up | `equinox/internal/modules/sso` (go-oidc: discovery, JWKS, ID token; PKCE S256, state, nonce, userinfo cross-check) |
| Required-mode guards | `equinox/internal/modules/auth/sso.go`, `service.go` |
| Identities | `sso_identities`, `sso_identities_by_user` (migration 059), claimed with `IF NOT EXISTS` |
| Pending sign-ins, tickets, step-up tokens | Redis, `<prefix>sso:*`, 5-15 minutes |
| Web client | `web.strafe.chat/src/lib/sso.ts`, `pages/SsoCallbackPage.tsx`, `pages/SsoFinishPage.tsx` |
| Desktop loopback | `desktop/electron/src/ssoLoopback.js`, `desktop/src-tauri/src/sso.rs` |

The API endpoints are documented on every instance at `/docs/` (REST → Single sign-on).
