# Federation

How independent StrafeChat instances talk to each other, what was true about the codebase
before this existed, and what the design does and doesn't cover.

## Starting point (codebase analysis)

StrafeChat is three services: **equinox** (Go/Fiber REST API and the **stargate**
WebSocket gateway, sharing ScyllaDB + Redis), **nebula** (a small object store serving
avatars, emoji and attachments over HTTP), and the **web** client (SolidJS). Before this
work the system was strictly single-instance:

- **Identity** was a local snowflake id plus a username (then paired with a #0001
  discriminator; usernames have since become unique on their own), with lookup tables
  keyed by email and username. Nothing carried a "which server" notion.
- **Rooms** (PMs, group PMs, space channels) stored participants as local user ids;
  messages lived in one `messages` partition per room with local snowflake ids.
- **E2EE** (Olm/Megolm through matrix-sdk-crypto) already used Matrix-shaped identifiers,
  but with a synthetic server name (`@<id>:strafe.internal`, `!<room>:strafe.internal`).
  The key-exchange endpoints (`/devices/keys/query`, `/keys/claim`, `/send_to_device`)
  parsed and discarded the server part.
- **Deployment** had a development compose file (no web image, no TLS, secrets in a
  mounted `.env`), and both Go entrypoints aborted if `.env` was missing, which made
  configuring containers purely from the environment impossible.

The E2EE layer turned out to be the load-bearing decision: because it already spoke in
`@user:server` / `!room:server`, federation could be built by making those names *real*
rather than by re-plumbing the crypto.

## Design

### Instance identity and discovery

An instance is identified by its **domain** (`FEDERATION_DOMAIN`, e.g. `chat.example.com`)
and an **Ed25519 signing key** (auto-generated into `FEDERATION_KEY_FILE`, or supplied via
`FEDERATION_SIGNING_KEY`). It publishes an instance document at
`https://<domain>/.well-known/strafe` (also at `/federation/v1/instance`):

```json
{
  "domain": "chat.example.com",
  "version": 1,
  "api_url": "https://chat.example.com/api",
  "gateway_url": "wss://chat.example.com/gateway/events",
  "federation_url": "https://chat.example.com/api/federation/v1",
  "key_id": "ed25519:1",
  "public_key": "<base64>",
  "software": { "name": "strafe-equinox", "version": "..." }
}
```

Peers cache this for an hour and re-fetch on a signature failure (key rotation).

### Naming

| Thing | Local form | Federated form |
| --- | --- | --- |
| User, as typed by people | `alice` | `alice@chat.example.com` |
| User, for the crypto engine and S2S payloads (FID) | `@<id>:<local domain>` | `@<origin id>:<home domain>` |
| Room, for the crypto engine | `!<id>:<local domain>` | `!<origin room id>:<origin domain>` |

The *origin* id of a user is what their home instance calls them; the origin of a room is
the instance that created it. Every participating instance must agree on these strings so
Olm sessions and Megolm room keys (which embed the room id) line up.

### Shadow users

A remote user gets a local **shadow row** in `users` with `home_domain` and `remote_id`
set and no email/password. It is never in the email or username lookup tables and can't
log in, but every existing code path that resolves a user id (participants, mentions,
message senders, key-exchange reachability checks) works unchanged. `users_by_remote`
maps `(home_domain, remote_id)` back to the shadow. Profiles (username, display name,
avatar, banner, bio, about me, pronouns, bot flag) are refreshed whenever the home instance
relays a change (`POST /federation/v1/users/update`). Profile badges stay instance-local:
they are something an instance's administrators grant, not something a peer asserts. The bot
flag is settled when the shadow is first created: a PM with a bot is plaintext, so a home
must not be able to declare a person someone here has been writing to a bot afterwards, and a
bot stays one.

#### Deleted accounts

An instance administrator can delete a local account or bot (`DELETE /instance/users/:id`).
The home instance removes the account outright - its `users` row and its username and email
claims, so the name is free at once - after tearing down what was the account's through the
usual relays (leaves, unfriends, group leaves), and last tells every peer it
has met with `POST /users/delete {"user": "<FID>"}` through the durable outbox, so the
notice arrives after those relays. All of them, not only the account's current contacts: an
instance it has since left still holds its shadow. The home keeps no record of where each
account has been; a peer that never met it learns only that an opaque id is gone, and ignores
it. A peer counts as met once a relay reached it or it was given a profile
(`GET /users/lookup`, `GET /users/:id`, a bot's). A blocked peer is not told, nor is one that
stays unreachable for the outbox's 7 days.

A peer never deletes the shadow: messages, reactions and pins it holds name the shadow's id.
It ends what its own users had with the account (friendships and requests, membership of
spaces hosted there, group PMs - with `SESSION_ROTATE` for the remaining members - and a
call), then turns the shadow into a **tombstone**: row and `users_by_remote` mapping kept,
every profile field blank, `deleted_at` set. A 1:1 PM keeps the tombstone as its other
participant (it renders as "Deleted User" and refuses new messages and calls). Identity is
by FID everywhere, so a new account that takes the freed name has a new id and gets a new,
separate shadow; nothing carries over.

- A tombstone is never resurrected or renamed: a later profile for the same FID is ignored.
- A notice is accepted only for the sender's own accounts (`403` otherwise) and is
  idempotent (`204` for an unknown account or one already tombstoned).
- History, search hits and pin lists name a deleted local author as `{"fid": ..., "deleted":
  true}` instead of leaving the sender out, so a mirror keeps those messages. From the
  account's own home that makes a tombstone; from a third instance it is only a hint: the
  account's home is asked, and only its `404` makes a tombstone (a profile means the hint was
  wrong).

### Mirrored rooms

Each participating instance keeps its **own** room row, participant rows and message rows
under local ids, so listing, read state, mention counts and the gateway all keep working
per instance. Two mapping tables tie the copies together:

- `federated_rooms` / `federated_rooms_by_origin`: local room id ↔ `(origin_domain,
  origin_room_id)`.
- `federated_messages` / `federated_messages_by_origin`: local message id ↔
  `(origin_domain, origin_message_id)` for messages that crossed an instance boundary
  (edits, deletes and replies reference messages by origin id).

PMs and group PMs are mirrored this way between the instances of their participants.
Space channels are mirrored too, but with one difference: a channel keeps the **origin's
message ids** on every instance (every message in it is stored by the origin first), so
replies, reactions and ordering agree everywhere without a lookup. See "Spaces across
instances".

### Server-to-server protocol

All S2S calls are JSON over HTTPS under `<federation_url>` and are signed:

```
X-Strafe-Instance:  sender domain
X-Strafe-Timestamp: unix seconds        (rejected if more than 5 minutes off)
X-Strafe-Nonce:     random per request  (rejected if seen before, 10 minute window)
X-Strafe-Signature: ed25519:1=<base64 signature>
```

The signature covers `strafe-fed-v1 \n METHOD \n <path after /federation/v1, with query>
\n timestamp \n nonce \n sha256(body)`. Signing the federation-relative path (not the full
URL path) means a reverse proxy may mount the API under any prefix.

| Endpoint | Purpose |
| --- | --- |
| `GET /users/lookup?username` | resolve a handle to a profile |
| `GET /users/:id` | profile by origin id |
| `POST /users/update` | a user's profile changed |
| `POST /users/delete` | one of the sender's accounts was deleted by its administrators; the receiver forgets it and tombstones its shadow (see "Deleted accounts"). Only for the sender's own accounts |
| `POST /users/presence` | how a user now appears to others - their status and what they are playing - for the receiver's users who are their friends or share a space with them |
| `POST /relationships` | a friend request, acceptance or teardown from the sender's user to one of the receiver's |
| `POST /rooms` | the origin announces a new room and its participants. The receiver admits each of its own users through the same gate a local account passes to start a conversation (never across a block; under `PM_POLICY=shared` only friends or people sharing a space) and answers `403` when none of them may be reached |
| `PUT /rooms/participants` | full member set after add/remove; accepted from the room's origin only (only a group's creator may change membership, and the creator lives on the origin). Newly added users of the receiver pass the same gate as above |
| `PATCH /rooms` | name / E2EE setting changed; accepted from the origin only. `e2ee_enabled` may change on a group only, never on a 1:1 PM, which is encrypted for life |
| `POST /rooms/typing` | typing indicator |
| `POST /rooms/bot_pm` | asked by the instance of whoever opens a PM with a bot, before the room exists there: open it on this side too. Answers with the name the PM goes by, or a refusal with a code (`pm_refused`, `bot_pms_off`, `bot_to_bot`, `user_not_found`); see "PMs with a bot" |
| `POST /rooms/messages`, `PATCH /rooms/messages`, `POST /rooms/messages/delete` | message lifecycle (including system messages); in a space's channel accepted only from its origin, `403` from anyone else |
| `POST /rooms/reactions`, `POST /rooms/reactions/delete` | a reaction added to / withdrawn from a message |
| `POST /rooms/pins` | a user pinned or unpinned a message in a shared room |
| `POST /rooms/voice/join`, `/leave`, `/self`, `/ring`, `/decline` | asked of the room's origin: a token for the call it hosts, and the caller's later actions. A leave may name its `session_id`; if that is not the current state's session the origin answers `204` and does nothing, so a leave still in flight cannot end a newer join |
| `POST /rooms/voice/states` | asked of a room's origin by an instance holding a copy of its voice states: who is really in these rooms, at most 64 (see "Calls across instances") |
| `POST /rooms/voice/state`, `POST /rooms/voice/call` | pushed by the origin: a voice state changed or left (`moved_to`, a room ref in the origin's ids, on a left caused by a moderator's move), the call started / changed / ended |
| `GET /spaces/invites/:code`, `POST /spaces/join`, `POST /spaces/leave`, `POST /spaces/invites` | asked of a space's origin: preview an invite, redeem it for one of the asking instance's users (the answer is the whole space), leave, mint an invite |
| `POST /spaces/messages`, `PATCH /spaces/messages`, `POST /spaces/messages/delete`, `POST /spaces/reactions[/delete]`, `POST /spaces/pins[/list]`, `POST /spaces/messages/list`, `POST /spaces/messages/get` | asked of a space's origin by a mirror on behalf of a member: write into, react and pin in, and read a channel (history and its pin list) |
| `POST /spaces/events` | a space's origin reports one of its events: `upsert` with the whole event and its counts, or `delete` with its id |
| `POST /bots/commands` | asked of a bot's home by an instance with a room it is in: the commands it declares |
| `POST /interactions` | asked of a bot's home by a person's: they used one of its commands, pressed a button or menu on one of its messages, or sent a form |
| `POST /interactions/reply` | the bot's home tells the person's what the bot answered, when that is for them alone |
| `POST /spaces/commands` | a space's origin reports who may use a bot's commands |
| `POST /spaces/manage` | asked of a space's origin by a mirror on behalf of a member who may manage it: one of `space.patch`, `space.image`, `role.create/update/delete`, `role.positions`, `member.roles/role/kick/ban/tempban/unban`, `timeout.set/end/list`, `automod.list/put/delete`, `bans.list`, `invites.list`, `invite.delete`, `audit.list`, `room.create/update/delete`, `rooms.reorder`, `room.move`, `override.put/delete`, `emoji.create/rename/delete`, `space.transfer`, `space.delete`, `bot.install`, `member.add`, `member.profile`, `member.birthday`, `voice.moderate`, `voice.disconnect`, `voice.stage`, `event.create/update/cover/delete/answer/people`, `thread.join`, `thread.leave`, `thread.member_add`, `thread.member_remove`, `commands.set`, `bots.list`, `bot.report`, `bot.reports.dismiss`, `instances.list`, `instances.remove_outsiders`; answers with the result and the relays captured for the asker |
| `POST /spaces/sync` | asked of a space's origin by a mirror: a fresh snapshot to reconcile against |
| `POST /spaces/members/list` | asked of a space's origin by a mirror: the next page of members (the join and sync replies carry the first page and a cursor) |
| `POST /spaces/update`, `/spaces/members`, `/spaces/roles`, `/spaces/rooms`, `/spaces/emoji`, `/spaces/peers`, `/spaces/delete` | pushed by the origin to every instance mirroring the space: settings, membership and roles, roles, channels and overrides (and their order), custom emoji, which instances are in the space, deletion; threads travel as rooms of type 6 with their `thread` state, and are created and edited on the origin |
| `POST /spaces/threads/members` | pushed by the origin when people come to a thread or leave it (`added` with `joined_at`, `removed`), to the instances with a member who can view the thread, and to the home of whoever was removed |
| `POST /keys/query`, `POST /keys/claim`, `POST /to_device` | E2EE key exchange for the receiver's users. The body names the requesting user (`requester`, a FID on the signing instance, for the key endpoints; `sender` for to-device); the receiver serves each of its users only when the two may exchange keys - a shared room, or friends who do not block each other, the gate its own clients go through - and refuses a request without a requester. Per-peer rate limits apply (600 queries and 300 claims a minute) |
| `GET /discover` | the spaces and bots this instance lists publicly and shares, for the asker's Discover page |
| `GET /bots/:id` | a public bot of this instance and its application, by client id, for a consent screen elsewhere; `404` with code `bot_not_found` otherwise |
| `POST /bots/accept` | asked of a bot's home by the origin of a space about to add it: the bot's profile and a signed ticket for that space |
| `POST /bots/installed` | the origin tells the bot's home it was added (with the ticket); the home mirrors the space |
| `POST /bots/report` | tells a bot's home that someone reported it: the reason and what they wrote, never who |
| `POST /users/report` | the same for a person: `{"user": "<FID>", "reason", "details"?, "room"?, "message"?}`. `room` and `message` only name a message in a space's room, never its text (see "Reports, and blocking one account") |
| `POST /spaces/timeouts` | pushed by the origin when someone is timed out or a timeout is ended (`user`, `until`; without `until` it ended), to that person's instance and to those with a member who can time people out; only the latter get `by`, `reason` and `created_at` |
| `POST /spaces/bans/own`, `POST /spaces/bans/appeal` | asked of a space's origin for one of the asking instance's own users: whether they are banned from the space (and what became of their appeal), and their one appeal against the ban. The asker need not be a peer of the space, since banning its last member there ends that |
| `POST /spaces/join_listed` | asked of a space's origin: add one of the asking instance's users to a space it lists publicly, no invite (the answer is the whole space) |

Authorization rules on the receiving side: an instance may only announce rooms it created,
relay messages/edits/deletes/typing for its **own** users, touch rooms one of its users
participates in, and act on relationships between its **own** user and one of ours. For a
space, only the origin may push changes to a mirror, and only an instance that mirrors the
space (one of its users is a member) may ask the origin for anything in it; the acting
user must belong to the asking instance. Profiles in payloads are trusted only for the
sender's own users; a third instance's user is fetched from their home before a shadow
is created (the origin of a space relays messages from members of any instance, so a
mirror may fetch a sender's profile from a third instance the first time).

Relays are fire-and-forget from the user's point of view: the local write and gateway
event happen first, then the relay is queued, and a slow or absent peer never fails or
delays the user's own request. Every relay but typing, presence and call state is written
to `federation_outbox` before it is sent and deleted once the peer has taken it. One
worker per peer sends that peer's entries in order (so a message sent right after its
room was created cannot overtake the room announce) and, when the peer cannot be reached,
retries with backoff (1 s doubling to 30 s) until it can - so a peer that was down gets
everything it missed, in order, when it comes back, and a mirror converges without a
resync. A reply the peer will only repeat (a 4xx other than 408, 425 and 429) drops the
entry; an entry nobody could deliver in seven days expires. While a peer is unreachable
its row in `GET /federation/peers` carries `last_error`, `last_failure` and `pending`
(entries waiting), cleared by the next relay it takes. The API process drains the outbox;
the gateway, which relays presence only, writes entries and wakes the API over Redis.
Typing, presence and call state describe the moment and are superseded within seconds,
so they are sent once, from memory, and dropped if the peer is away. A voice state lost
this way is put right by the pull described under "Calls across instances".

### Friends across instances

A friend request to `alice@chat.example.com` resolves the handle through
`GET /users/lookup` on her instance (creating or refreshing her shadow row), stores the
request locally against the shadow id, and relays it with `POST /relationships`
(`action: request`). Her instance stores it the other way round - from *your* shadow row
to her - and shows it to her like any local request. Accepting relays `accept`; declining,
withdrawing, unfriending and blocking all relay a single `remove`, and the receiving side
tears down whatever still stands (its own state says which it was). Two requests that cross
become a friendship on both sides. Blocks are never announced: a request from someone the
recipient has blocked is accepted with `204` and dropped, so the sender's instance learns
nothing. Because shadows are ordinary `users` rows, the friends list, pending requests and
nicknames need no extra tables; `home_domain` on the relationship's user object is what the
client renders as `@domain`. Profile changes are relayed to the home instance of every
remote friend, not only to instances sharing a room.

### Presence across instances

Whenever a user's presence changes - the gateway marking them online or offline, or a
status/custom-status change through `PATCH /users/@me` - the instance tells the home
instance of each remote *friend*, and every instance that shares a *space* with the user
(see "Spaces across instances"), how the user now appears to others (`POST
/users/presence`; invisible already reads as offline). The receiver writes it to the
shadow row and publishes `PRESENCE_UPDATE` to the shadow's local friends and shared
spaces, so the status dot moves live and the next READY carries it. A freshly accepted
friendship exchanges presence in both directions so the new friend starts with a real
status. Friends and fellow space members only, which is who the local gateway tells as
well; people who merely share a PM are not told, matching local behaviour. The gateway process therefore needs the same federation
configuration and signing key as the API (the compose file gives both services the
`federation-data` volume); it loads the key but never creates it, so the API always owns
the identity. If a peer goes down mid-session its users stay at their last known status.

What someone is playing travels with their presence. A presence carries `activities`: at
most one entry, `{type: "playing", name, started_at}` (`started_at` in unix milliseconds),
present only while the user does not read offline to others - so an invisible user's game
never leaves their instance, and changing game while invisible sends nothing at all. The
user's home instance relays a change of activity like a change of status. The receiver
takes an activity from `POST /users/presence` only - the user's own instance speaking - and
checks it the way its own gateway checks a client's report: more than one entry is refused
with `400`; control, line-breaking and bidi characters are stripped, the name must keep a
visible character and at most 128 code points, and an entry of a type it does not know, or
with a name that does not survive that, is dropped while the status still applies;
`started_at` is clamped into the last seven days. A relay without `activities` means
"playing nothing", which is also what an instance from before activities sends. The
receiver keeps the activity in Redis only, never on the shadow row: one key per remote user
(`<REDIS_CACHE_PREFIX>presence:activity:fed:<id>`), expiring after 12 hours, deleted when a
relay clears it or says the user is offline. A game can outlast that, so while the user
keeps playing their home relays their presence again every four hours (its gateway renews
its own copy hourly), and each relay renews the receiver's 12 hours. If an entry does lapse
on a receiver - the home went quiet for half a day - the receiver's clients may still show
the game, so a later relay of "playing nothing" from a user who is online is published
even though it changes nothing in the receiver's store. Snapshots, member pages, member relays and
joins carry status only and never set or clear an activity - they describe members of any
instance, and member relays are written to `federation_outbox`, a ScyllaDB table. Redis's
periodic snapshot (the compose file runs it with `--save 60 1`) can copy these short-lived
entries, like the gateway's own per-connection ones, into the snapshot file on the
instance's disk, where each stays until a later snapshot is taken without it; nothing else
writes them down.

The song someone is listening to travels beside the game, in its own field so an instance that
reads `activities[0]` as "Playing" never shows a song as a game: `listening`,
`{type: "listening", name, artist?, album?, player?, started_at?, ends_at?}`, under the same
rules - present only while the user reads online, relayed only by `POST /users/presence`,
cleaned the same way (artist and album at most 128 code points, player 32; an optional field
that does not pass is dropped, and an end more than 12 hours after the start is dropped), kept
in Redis only under its own key (`<REDIS_CACHE_PREFIX>presence:activity:fedl:<id>`) with the
same 12-hour life, and cleared by a relay without it. The cover art is never relayed: a home
shows its own users the cover through its own image proxy, and a peer gets the song without
it, so no instance makes another fetch an address one of its users chose. Songs are never kept
in recent activity.

### Reactions across instances

Reactions on messages in federated PMs and groups are relayed (`POST /rooms/reactions`,
`POST /rooms/reactions/delete`) with the message referenced by origin id, exactly like
edits and deletes, and applied with the same per-message cap and gateway events as a
local reaction. A `custom:<id>` reaction is the origin's custom emoji id; a client that
does not know that emoji shows an empty pill, as it already does for a local reaction with
an emoji from a space the viewer is not in.

### Calls across instances

LiveKit servers do not federate, so a call in a federated PM or group runs on **one**
LiveKit: the one belonging to the room's *origin* instance (every peer knows it from the
room mapping). The origin mints every token, owns the voice states and the ringing call
object, and relays each change to the other instances in the room, which mirror them so
their READY payload, `GET /rooms/:id/voice/states` and gateway events work unchanged. A
user on another instance joins through their own API as usual: it asks the origin
(`POST /rooms/voice/join`, synchronous) and hands back the origin's public LiveKit URL
and token; leave, mute/camera flags, ring and decline are relayed to the origin the same
way. Participants in such rooms are named `<federated id>.<session>` towards LiveKit, so a
client on any instance can tell who a participant is; the E2EE media keys reach them over
the federated to-device channel like all other Olm traffic, and a key announcement names
the call's room by its federated identity (`!origin:domain`), never by a local id - a PM
or a mirrored channel has a different local id on every instance, and a key filed under
the sender's id would never match the receiver's call. Consequences: the origin's
`LIVEKIT_URL` must be reachable from the other instance's users, both instances need
voice configured (an instance without LiveKit has no voice routes at all), and if the
origin has no LiveKit the call cannot happen in that room. Voice rooms of a federated
space work the same way, on the space origin's LiveKit.

**Relays.** The origin relays every voice state change (`POST /rooms/voice/state`), in a
space's voice rooms as well as in PMs and groups. Voice relays and `/rooms/voice/call` also
reach the instance whose request caused the change: the reply to that request says nothing
about voice, so the usual skip of the asker and the capture in `/spaces/manage` do not
apply to them. In a space, both go only to peers with a member who can view the room (see
"Spaces across instances"). A state's relay also always reaches that user's home instance
when it is a peer, because that instance has to hang them up. `moved_to` goes only to peers
that can view the destination and to the moved user's home; naming a private room to
anyone else would say who is in it, so they get the same left without it. A mirror maps
`moved_to` to its own room id and, if it has none, omits it and still applies the left.

**The pull.** A relay is one attempt, a lost left would leave a ghost, and clients key their
media to whoever the states list. So on every voice sweep (30 s) an instance asks each
origin about the rooms it holds states or a call for:

```json
POST /rooms/voice/states
{"rooms": [{"origin_domain": "...", "origin_room_id": "..."}]}

{"rooms": [{"room": {...}, "gone": false, "states": [...], "call": {...}}]}
```

A request names at most 64 rooms (`voice.MaxSyncRooms`; more answers `400`), and a mirror
with more sends several; a Redis lock keeps API replicas from each asking in the same sweep.
The route answers `200` whenever it exists, so a `404` for the whole request can only mean
an origin too old to have it. `gone` is per room: not found, the asker is not a peer, not
hosted here, an invalid ref, or voice disabled. A room may be left out of the reply (it
stops at 3 MiB, or the room's viewers could not be read) and is simply asked about again.
Anything else is a 5xx, and the asker keeps its states. A pull, a join's reply and a
snapshot all go through one function on the mirror (`applyOriginAnswer`): a state written
after the question went out stands, a user a left relay has removed since stays removed,
and it only ever changes the local copy. It never goes through a leave, which would ask the
origin to remove users it may be hosting itself. How long a stale state can last is in
`VOICE.md`, "Calls across instances": under a minute while the origin answers, about five
minutes when it does not.

**Private rooms.** In a space, what the pull and a snapshot say depends on the asker:
everyone in the room when it is open or one of the peer's users can view it, otherwise only
the peer's own users. A peer with no viewer gets no relays for the room, not even lefts,
since a left is occupancy too; only its own users' states still reach it. So a peer that
loses its last viewer in the middle of a call has everyone else's states cleared by its next
pull, within about a minute, and its own users still in the call stay listed. A peer that gains its first viewer in the middle of a call hears of it at the
next relay for that room or the next resync, up to 30 minutes later.

**Running calls.** Relays only carry changes, so a snapshot (`/spaces/join`,
`/spaces/join_listed`, `/spaces/sync`) carries `voice_rooms: [{room, states}]`, optional,
filtered per peer as above and capped at 1 MiB. It is absent when nobody is in voice. A
mirror only adds what a snapshot says; removal is left to the pull.

Ending a room ends its call: deleting a room or a space, an instance administrator's
takedown and a mirror being dropped all publish a left for each state, on the origin and on
mirrors, and the origin removes the LiveKit participants. Removing a member of a mirrored
space clears their copy at once instead of waiting for the relay.

### Spaces across instances

A space is hosted by the instance that created it, its **origin**, which stays the one
authority for membership, roles, permissions, channels, bans and settings - the
Discord-shaped model, chosen over Matrix-style distributed state because every check a
space needs (role hierarchy, channel overrides, slowmode, bans) already runs on one
server here and would otherwise have to be resolved between servers that disagree.

Every other instance with a member keeps a **mirror**: its own `spaces` row, room rows,
roles, overrides and member rows under local ids, so READY, local permission checks,
unread state, search and the gateway work unchanged for its users. `federated_spaces`
(and the room mapping tables for each channel) tie the mirror to the origin;
`federated_space_peers` is kept by the origin: which instances mirror each space.
Role ids are the origin's on every instance (they only need to be unique within the
space), room and space ids are local and mapped, members are shadow users, and - unlike
a PM - a channel's messages keep the origin's ids everywhere.

- **Joining.** An invite for a space on another instance is `code@domain`. The joining
  instance asks the origin to redeem it (`POST /spaces/join`) on behalf of its user; the
  origin applies the same checks a local join gets (invite validity, bans), adds the
  user as a shadow member, and answers with the whole space - settings, roles, channels
  with overrides, custom emoji, the other instances in the space, any calls already
  running, and the first page of members with profiles plus a cursor for the rest (`POST
  /spaces/members/list`, `FEDERATION_MEMBER_PAGE` members per page, 1000 by default, up to
  100,000 members). The joiner builds the mirror from that and is a member from then on. A
  second user of the same instance just gets added to the existing mirror. Only the origin
  admits anyone: a mirror's space widget carries no `instant_invite`, and a code stored for
  a mirror (its widget used to mint them) answers `404` and goes at the next resync.
- **Writes go to the origin.** A member on a mirror sending a message, editing or
  deleting one, reacting, leaving, or minting an invite has their instance ask the origin
  (`/spaces/messages`, `/spaces/reactions`, `/spaces/leave`, `/spaces/invites`). The
  origin runs its usual checks - channel permissions, slowmode, @everyone gating, message
  ownership for edits, bans - stores the result, relays it to every *other* mirror, and
  answers; the asking instance applies the answer itself (it is skipped in that fan-out
  so nothing arrives twice). A system message the request caused (a pin, a join, a leave)
  is not in that answer, so it is relayed to the asking instance as well, and receivers are
  idempotent on the origin's id. On a first join the mirror may not exist yet: it answers
  `404`, the relay is dropped, and the notice arrives with history. The origin's refusal
  reaches the member as a local refusal would: `/spaces/messages`, `/spaces/reactions` and
  `/spaces/pins` answer with its status and reason, plus the optional fields `code`, `rule`,
  `requirement`, `level` and `retry_after` (and a `Retry-After` header on slowmode). A 4xx
  is the origin's decision. A 5xx or no answer decided nothing and counts as the origin
  being unreachable, which is `502` on a write. Typing goes to the origin the same way and
  is passed on; the origin judges the typer by View and answers `403` to someone who lacks
  it. A mirror never sends `/rooms/messages` relays for a channel, edits and deletes
  included: they go through `/spaces/messages`, and the origin's relays carry them to
  everyone else.
- **Reads come from the origin.** A mirror only holds what was relayed since one of its
  users joined, so a channel's history (`GET /rooms/:id/messages` with any of the
  `before`, `after` and `around` cursors - paging, jump-to-message, reading downward out
  of a jumped-to window) is read from the origin, as the asking member may see it, and
  kept locally as it is read. A refusal stands, because a copy must not show what the
  origin just said no to; only when the origin cannot be reached is the local copy
  served. `GET /rooms/:id/messages/:msg_id` follows the same rule, at one S2S call per GET,
  and answers `502` with no copy and no origin. Search works the same way: a channel or
  space-wide search on a mirror runs on the origin (`POST /spaces/messages/search`, the
  member's channel permissions and the E2EE skip applied there), so it covers history from
  before the mirror existed. Only a relayed message must name a sender still in the room;
  history, pins, search hits and a single get keep the messages of people who have left.
  In a channel a message reference's id is used as it stands, stored here or not: a reply
  can reach a mirror before its parent, and a pin can name a message older than the
  mirror. Edits and reactions on a message not stored here still answer `404`. The member
  list, roles and channel structure are read locally - they are complete.
- **Changes flow down.** Settings, icon/banner, role create/update/delete and order, member
  roles, channel create/update/delete and reorder, overrides, kicks, bans and the space's
  deletion are pushed by the origin to every mirror, which applies them and emits the
  same gateway events its own clients would see for a local change. A kicked, banned or
  departing member's instance drops the mirror once no local member is left; a banned
  user's rejoin is refused by the origin. Settings on the wire (`SpaceInfo`) gained
  `automod_flags`, `automod_mention_limit`, `birthday_room` (the origin's room id, `""`
  clears it) and `birthday_message`: absent means unchanged, while zero and `""` are real
  values. Order matters to a mirror working out who can see what, so a moved room's upsert
  goes before the reorder, a deleted Section's children are upserted before its delete, and
  a deleted room's threads are deleted before it. A message that unarchives a thread sends
  a `/spaces/rooms` upsert to every mirror, and a new thread's upsert goes before its
  `thread_created` notice. An instance administrator's takedown is relayed like the owner's
  delete; it runs only on the origin, and a mirror is refused one.
- **Management goes to the origin too.** A member on a mirror who may manage the space
  (by the mirrored roles, which are the origin's) changes settings, icon and banner,
  roles and members' roles, channels, their order and overrides, custom emoji, invites,
  kicks, bans and ownership, moderates people in voice, or deletes the space, through one
  call: `POST /spaces/manage {op, params}`. The origin runs the operation as that member
  with every check a local member gets (permissions, role hierarchy, owner-only rules, the
  typed name on delete), and answers with the operation's result **plus the relays the
  operation produced for the asking instance** - captured instead of sent. The mirror
  applies those exactly as it applies relays that arrive on their own, so after the call
  its state is what every other mirror has and the REST reply is served from it. Lists
  the mirror does not hold (bans, invites, the audit log) are read the same way, with
  users mapped to local ids and invite codes returned as `code@origin`. `space.patch` also
  takes `federation_policy`, `federation_instances`, `verification_level`, `automod_flags`, `automod_mention_limit`, `birthday_room` and
  `birthday_message`; an older origin ignores them, so a patch of only these gets its `400`
  "no fields to update".
- **Edit history.** Where a space keeps what messages said before an edit (`edit_history` in
  `SpaceInfo`, set with `space.patch`), only its origin does. A mirror stores no earlier version; it
  asks with `POST /spaces/messages/edits` (a room, a message and the member asking) and the origin
  answers `{"items": [{"content", "written_at", "emojis"?}]}`, newest first, to the author and to
  members with Manage Messages. Mentions travel as in a message.
- **Message retention.** `retention_days` in `SpaceInfo` and on a room (`0` follows the space, `-1` keeps
  everything) say after how many days messages are deleted. Only the origin deletes, and it relays each
  one as an ordinary `DELETE`. A mirror shows the setting to its people and applies nothing itself.
- **Age restrictions.** `age_restricted` on a room or in `SpaceInfo` means nobody under 18 sees it.
  Each instance judges its own people, by the date of birth it holds, and sends nobody's age or
  the answer to anyone: the origin relays such a room to a peer with any member who may view it,
  as it does for others, and the mirror leaves its minors out when it decides who sees what
  (`Snapshot.roomPermissions`). A join, and a change to the mark, are checked on the person's own
  instance before the origin is asked. A marked space is never offered to other instances'
  Discover. An instance whose operator has these rooms off (`AGE_RESTRICTED_ROOMS`, the default)
  shows them to none of its people and lets none of them join a marked space. The origin is not
  told and relays as usual; the mirror answers a message or an edit there with `204` and keeps no
  copy. Turned on later, history is read from the origin as ever.
- **Spoiler rooms.** `spoiler` on a room is for clients, which ask before opening it. It keeps
  nobody out and changes nothing about what is relayed.
- **Which instances may join.** `federation_policy` and `federation_instances` on a space let in
  anyone, only accounts of its origin, or those and the accounts of listed instances, people and
  bots alike. It comes after the operators' own allow and block lists and can only narrow them.
  The origin decides on every way in (an invite, Discover, `member.add`, `bot.install`) by the
  home of the account, so a mirror need not know the setting; it gets a copy in `SpaceInfo` to
  show, and one it cannot read is shown as closed. `GET /spaces/invites/:code` answers with the
  setting and `closed`, whether the asking instance is kept out, so that people learn it before
  they try. A change removes nobody: `instances.list` counts the members by instance, and
  `instances.remove_outsiders` kicks those no longer let in, a batch at a time, for someone with
  Kick Members. The rule is about membership, so it does not hide what a space chooses to
  publish: an announcement room can still be followed from an instance whose accounts cannot
  join, and copies a peer already holds are not taken back.
- **Events.** A space's events live at its origin and keep the origin's ids on every mirror. The
  origin relays each one, whole, with `POST /spaces/events` (`upsert`, or `delete`, which also
  means the instance has nobody left who may see it), and puts them in the snapshot. One in a
  room goes only to peers with a viewer of that room, like its messages. `start_at` is the
  first occurrence; each side works out the current one. A mirror's member answers through
  `event.answer`, so the origin alone counts and enforces the capacity, and `rev` keeps an
  older count from replacing a newer one. The reminder a person asks for is never sent: their
  own instance keeps it and reminds them, from its own copy of the event. A picture set from a
  mirror stays on the mirror's object store and only its address goes to the origin.
- **Bot commands.** A bot's home keeps the commands it declares and answers for them
  (`POST /bots/commands`, remembered for five minutes). Using one goes straight from the
  person's instance to the bot's, not through the space's origin, and each of the two checks it
  by its own copy of the space. Who may use what is the origin's: set there (`commands.set`),
  relayed with `POST /spaces/commands` and part of the snapshot. Rooms in those settings travel
  as hashes, so a mirror does not learn of a room it was never told about. The bot answers in
  the room as with any message, or for the person alone through `POST /interactions/reply`,
  which nobody stores. Such a message says who used which command. The origin believes that
  only when the person's own instance vouches for it: with a ticket it signed for this room,
  bot, person and command, which the bot's home hands on. Without one the message is posted
  and the claim is dropped.
- **Bots in end-to-end encrypted rooms.** A bot has no room key and reads nothing there; people can
  use its commands, buttons and forms, and its answer is the only plaintext such a room takes. The
  origin accepts one from a bot's home only with the person's ticket (a press has one too, naming no
  command), and marks it. A mirror believes that mark from the space's origin alone, and refuses any
  other plaintext for an encrypted room.
- **Buttons, menus and forms.** A message's `components` travel with it and its edits, like
  embeds. A press goes the way a command does, naming the message: the person's instance has
  checked that they can read it, and the bot's instance looks the button up on its own copy. A
  message only the person sees, and a form, are stored on neither side. The bot's instance signs
  what it showed them (a seal), the client hands that back with the press, and the bot's instance
  opens it; the person's only passes it on. What is written in a form goes to the bot's instance
  and nowhere else.
- **Who sees a room.** A mirror never asks the origin whether one of its members may see a
  room. It runs the origin's own rule (`Snapshot.roomPermissions`) over its copy of the
  roles, overrides and members: the owner and Administrators see everything, anyone else
  gets the override stack on the room's effective overrides (a synced room is judged by its
  Section, a thread by its parent room), and a private thread also needs membership or
  Manage Threads. Everything that rule reads therefore has to be on the wire.
  `permissions_synced` on a room is optional; a current origin always sends it in
  `/spaces/rooms` and snapshots, `false` included so that an unsync reaches mirrors, and
  when an older origin leaves it out the mirror's value stands. A mirror writes first,
  drops its permission snapshot, and only then tells its clients, and it says nothing
  about what did not change. A new room or an update goes space-wide only when `ViewersOf`
  says everyone, meaning @everyone can view it and no role or user override denies View;
  otherwise it goes to the viewers one by one. Where visibility may have changed, members
  who can view get `SPACE_ROOM_CREATE` and the rest `SPACE_ROOM_DELETE`, which also ends
  their gateway subscription to the room. A role given or taken, a role deleted, or a
  change to a role's View, Administrator or Manage Threads bit is re-evaluated the same
  way. A resync does this in two phases, everything written silently and then announced
  once, which is what heals a mirror on its first pass after an upgrade.
- **Timeouts.** The origin keeps them and holds everyone to them, whatever a mirror lets
  through. A mirror stores only until when its *own* people are timed out, so that it can tell
  them and refuse them before asking (`POST /spaces/timeouts`, and `timeouts` in the
  snapshot). About anyone else it learns something only when one of its members can time
  people out, passes that on to them, and stores nothing. A timeout ends by the clock on each
  side, so nothing is sent then. A temporary ban is `member.tempban`, apart from
  `member.ban`: an older origin would drop the duration and ban for good.
- **Automod rules.** A space's own rules on words and links are kept and applied at the
  origin only, to everyone who writes there. A mirror's managers read and change them there
  (`automod.*` in `/spaces/manage`; rooms travel as tags, so that no hidden room is named),
  and the mirror stores nothing. A refusal carries `notice` and `until`, and the answer to a
  message that broke a rule and was sent all the same `automod_warning`, both for the sender
  alone.
- **Who is in a thread.** The origin keeps it. A mirror's member who joins, leaves, adds or
  removes someone does so there (`thread.*` in `/spaces/manage`, with the checks a local
  member gets), and writing in a thread or being mentioned in it joins it there too. The
  mirror keeps a copy, because its view rule, its notifications and its badges read it. The
  origin sends each change with `POST /spaces/threads/members`, ahead of the message that
  caused it. When someone comes to a private thread their instance gets everyone in it, as
  this may be its first viewer; when an instance loses its last viewer it is told to drop
  everyone but its own people. After sending, the origin compares what it said with what it
  holds and corrects it, so two changes at once end the same everywhere. A snapshot carries
  the lists too (`thread_members`): complete for private threads, archived ones included, so a
  mirror clears whoever is not on them, and as additions for active public threads, up to
  5000 people. Without the field, because the origin is older or could not read it, a mirror
  changes nothing. An instance that gains its first viewer through a role instead has the
  whole list after the next resync; its own people in a thread are always right.
- **What reaches a peer.** In a space hosted here, `POST` and `PATCH /rooms/messages`,
  `/rooms/reactions[/delete]`, `/rooms/pins`, `/rooms/typing`, `/rooms/voice/state` and
  `/rooms/voice/call` go only to instances with a member who can view the room
  (`channelPeers`). It fails closed: if the viewers cannot be read, nothing is relayed. A
  peer that gains a viewer later loses nothing, since history is read from the origin.
  `POST /rooms/messages/delete` still goes to every peer, because it carries no content and
  a peer may hold a copy from when it had a viewer; a peer that never stored the message
  writes nothing. What this does not cover: room names and overrides reach every mirror,
  through snapshots and `/spaces/rooms`, whether or not it has a viewer. The mirror hides
  them from its clients, but it holds them.
- **Birthdays.** A date of birth stays on the member's home instance, which decides when
  the day has come. On a mirrored space it then asks the origin to post the greeting
  (`member.birthday`, no parameters), so it lands in the room everyone reads rather than in
  a local copy. The date is never sent. The origin limits it to one per member, space and
  day and otherwise takes the home instance's word for it. An origin that predates the op
  answers `400` "unknown action", which the mirror logs.
- **Role order.** A custom role's position is its rank, as on Discord, and the origin keeps
  positions unique and at least 1 (@everyone is 0). A new role goes in at position 1, just
  above @everyone (a bot's managed role on install too), and the roles above it that would
  collide move up one. One role moved with `role.update {position}` (the single-role REST
  route) swaps: it takes that slot, and the role holding it takes the moved role's old
  position; a free position is written as asked. That keeps the clients that reorder with
  one such request per role, reusing the positions the roles already hold, ending in the
  order they meant, whatever order the requests arrive in. (While a space still has two
  roles at one position, from before positions were kept unique, a move inserts and pushes
  up instead, as `role.positions` does.) A mirror moves several roles at once with
  `role.positions` (`{positions: [{role, position}]}`, 1 to 250 entries, Discord's Modify
  Guild Role Positions): each listed role takes the slot it asks for and the roles above it
  that would collide move up one. The origin runs the whole list as one request. Unless the
  asking member is the owner, every listed role and every requested position must be below
  their highest role; if any is not, nothing is written. The answer is every role of the
  space, in the wire form `/spaces/roles` carries. Each role that moved, the ones pushed up
  included, is relayed in the order the origin wrote them, which is how every mirror learns
  the new order. The mirror refuses a list naming @everyone, or a role it does not have,
  before asking, with the answer the origin's own REST API gives. An origin that predates
  `role.positions` answers "unknown action". The mirror then sends one
  `role.update {position}` per move, lowest requested position first. Such an origin
  writes each position as given, so the lists clients send (the moved roles' own
  positions, reassigned among them) end in the requested order once the last one is in.
  They are separate writes, though: if one is refused part-way, the moves before it stay
  applied.
- **Member roles.** Whether a member's role can be given or taken away depends on the
  role alone, as on Discord. A role below the actor's highest (for the owner, any role)
  can be given to anyone, or taken from anyone: the space owner and members who outrank
  the actor included. Roles at or above the actor's own that the member holds are kept as
  they are, and a bot's managed role is never given to anyone else or taken from its bot.
  Kicking, banning, renaming a member and resetting their space profile still need the
  member to rank below the actor. A mirror sends the single-role routes
  (`PUT`/`DELETE /spaces/:id/members/:userId/roles/:roleId`) as `member.role`
  (`{user, role, add}`: the member's FID, the role's id, `true` to give it and `false` to
  take it away; `add` is required). The origin applies it with the routes' own rules, as one
  set operation on the member's roles, so two changes racing each other both land, where a
  whole list read on the mirror and written back could undo one. A member who already holds
  the role (or, removing, does not) is success with nothing written or relayed. Otherwise
  the member relay is in the reply. An origin that predates `member.role` answers "unknown
  action", and the mirror then sends the member's whole new list as `member.roles`, which
  every origin understands, built from its own copy of the member. An origin that predates
  this section still refuses changes to the owner's roles by anyone but the owner, and to
  the roles of a member at or above the actor.
- **Space profiles.** A member's per-space nickname, avatar, banner, About Me, bio and
  pronouns live on their member row at the origin and travel with it: the snapshot, the
  member pages and every member relay carry all six as full state (a missing field means
  no override), and a mirror clamps what it applies to the origin's limits (nickname 32
  characters with control and bidirectional-override characters removed, About Me and bio
  190, pronouns 40, images http(s) only). A member on a mirror changes their own space
  profile, and a moderator with Manage Nicknames changes someone's nickname or clears
  their space profile, through `member.profile` (`{user, nick?, avatar?, banner?,
  about_me?, bio?, pronouns?}`: a missing key is unchanged, `""` clears). The origin runs
  the same checks as for a local member - Change Nickname for your own nickname, Manage
  Nicknames and a higher role for anyone else's; a member's other profile fields can be set
  only by that member, and a moderator may only clear them - writes the audit entry for a
  moderator's change, and relays the member. A space profile's images stay on the member's
  home instance's CDN; an instance only ever deletes images under its own `spaces/members/`
  keys. An origin that predates
  space profiles answers `member.profile` with "unknown action", and clients say the
  space's instance does not support them yet.
- **Bots.** A bot is installed into a federated space by a member whose account lives on
  the bot's instance: they approve the bot's consent screen there (the mirrored space is
  listed as a target, marked with where it is hosted), and that instance asks the origin
  (`bot.install`) to add the bot as that member, with the member's own grantable
  permissions. The origin creates the bot's shadow, runs the install exactly as a local
  one (Manage Space or Administrator required, the managed role at position 1, the
  audit entry) and relays the member and the role to every mirror; on the bot's own
  instance the member row is the bot itself, so its gateway connection gets the space in
  READY and every relayed message in it, and what it posts goes to the origin like any
  member's. Re-authorising re-applies permissions, kicking the bot (from any instance
  with the right to) removes it and its role everywhere, and an app's `spaces.join`
  (`member.add`) adds one of its instance's users through the origin the same way. No
  instance can add another instance's users.
- **Bots of another instance.** Someone whose account is not on the bot's instance adds it
  from their own, naming it `client_id@domain`. Their instance reads the application from the
  bot's home (`GET /bots/:id`, public bots only; a private one is answered like one that does
  not exist) and shows its own consent screen, which says where the bot runs and what that
  instance will receive. The approval goes to the space's origin, which checks Manage Space,
  has the bot's home vouch for it (`POST /bots/accept`), runs the ordinary install and then
  tells the home (`POST /bots/installed`, through the outbox). The home fetches the space
  (`POST /spaces/sync`) and mirrors it, and its bot gets it over the gateway. The profile is
  taken from the home, never from the instance asking. Accepting returns a ticket signed by
  the home for that origin, space and bot, valid for eight days; `/bots/installed` without it
  is refused, and accepting is limited to 120 an hour per instance, so an instance cannot make
  another mirror spaces at will. The bot's home holds what any mirror holds: the member list
  and the messages of rooms the bot can view. End-to-end encrypted rooms stay unreadable to
  it.
- **What a bot says about itself.** The application in `GET /bots/:id` carries `about`: when it was
  made, roughly how many spaces it is in, when what it asks for last changed, and what its
  developer says it does. It is always read from the bot's home over the signed channel, never
  from whoever passes the bot on, so it needs no signature of its own. The home is the only
  source of it, and may of course lie: clients say whose word it is. The origin of a space
  keeps what a bot asked for when it was approved there and compares it with what the home says
  now (remembered for ten minutes). That only ever shows; more permission always takes a person.
- **Reports, and blocking one account.** A report goes to the reporter's own administrators.
  If the reporter agrees, the reported account's home hears of it too (`POST /users/report`, or
  `POST /bots/report` for a bot; at most 60 an hour per instance and 50 open per account): the
  reason and what they wrote, from the instance and never from a name. For a person's message in
  a space's room it also says which message, and the home shows that to its administrators only
  if its own copy has it, written by that person, in a space the reporting instance is part of.
  The text is never sent. A report from a PM or group names no message, because that would say
  who reported it. A report of a bot also goes to the space's origin (`bot.report`), whose
  managers see it without a name.
  An instance's administrators can block a single account of a peer, person or bot, by
  `name@domain` (a bot's is `client_id@domain`) in the dashboard's user search, for good or for a
  while. It leaves every space hosted there, except one it owns, and cannot come back. Its
  messages, reactions, typing, calls and friend requests are refused, it is shown as offline,
  nobody there can start a PM with it, and in spaces hosted elsewhere its new messages are
  refused and its old ones shown without their content. Its instance stays a peer and nobody
  else on it is affected. Nothing announces a block: its home sees it leave, and refusals. Its
  device keys can still be asked for, so nothing is left unreadable once a block is lifted. A
  group PM keeps the person, but nothing they send there arrives, and a call hosted by a third
  instance is that instance's to end.
- **Bots in voice rooms.** A bot joins a mirrored voice room like any member of a mirror: its
  home asks the origin for a token (`POST /rooms/voice/join`) and the media runs on the
  origin's LiveKit, end-to-end encrypted. The bot's home serves the bot's device keys only to
  someone in the same voice room (`docs/VOICE.md`), and its copy of who is there can lag a
  joiner's keys, so before refusing it asks the origin once (`POST /rooms/voice/states`, at
  most once a second per room).
- **PMs with a bot.** They are plaintext, so they are not announced like a PM between people.
  The instance of whoever opens one asks the other's first (`POST /rooms/bot_pm`) and creates
  its copy only once that said yes. The person's home decides whether a bot may write to them
  ("Allow PMs from bots", blocks, a shared space); a block is answered like any other refusal,
  so it is never announced. Each side judges by its own records that one of the two is a bot,
  and nothing in the request says "plaintext": a peer cannot open a readable PM between two
  people, or turn one that exists into it. A PM announced through `POST /rooms` is stored
  encrypted whatever the peer says about it, and a bot is refused there.
- **Custom emoji** are part of the snapshot and relayed on create/rename/delete, keeping
  the origin's ids, so `<:name:id>` renders on every instance and the picker shows them;
  an emoji uploaded from a mirror is stored on that instance's CDN and recorded by the
  origin with its URL.
- **Resync.** A mirror asks its origin for a fresh snapshot (`POST /spaces/sync`) soon
  after the API starts and every half hour, and reconciles settings, roles, channels,
  members (fetched page by page; if a page cannot be fetched the reconcile adds members
  but removes none), emoji and the list of instances against it - the catch-up for
  anything that went wrong while the instance was down, on top of the outbox replaying
  the relays themselves. A member can ask for one any time (`POST /spaces/:id/resync` on
  their own instance). A space the origin no longer has is dropped: a `404`, or a `403`
  carrying the peer refusal (`ErrPeerNotAllowed`). The origin looks for the space before it
  checks the peer, so a deleted space always reads as `404`. `RequireInstance`'s "instance
  not allowed" is a policy on this whole instance and may be lifted, so a mirror survives
  it.
- **Presence and profiles.** The origin keeps the list of instances in each space and
  hands it to every mirror - in the snapshot, then `POST /spaces/peers` as instances come
  and go - and a mirror stores it under its own space id. A member's home instance
  therefore sends their presence and profile changes to every instance in the space
  itself, the origin and the other mirrors alike, and no instance ever relays what
  another instance's user is doing: `POST /users/presence` and `/users/update` keep the
  rule that a peer speaks only for its own users with any number of instances, so a
  space's origin cannot make one of its members look different elsewhere. A joining
  member's status travels with the join, so the member-add every mirror gets already
  carries it, and the snapshot carries every member's; what a member is playing comes only
  from their home instance's `POST /users/presence`.
- **Voice rooms** of a federated space run on the origin's LiveKit exactly like a call in
  a federated PM (the origin mints the token, mirrors keep the states; see "Calls across
  instances"). Moderating from a mirror happens at the origin, ahead of anything read
  locally, because a mirror's copy may be stale and only the origin's LiveKit can act:
  `voice.moderate` (`{user, mute?, deaf?, room?}`, `room` in the origin's ids) and
  `voice.disconnect` (`{user}`) run as the actor's shadow, so the permission checks and the
  audit entry are the origin's, and the relay that follows is what updates the mirror. A
  **stage** goes the same way, hands included: `voice.stage` (`{room, user, hand_raised?,
  speaker?}`) carries a member's own raised hand as well as a moderator's decision, and who
  is on stage comes back in the relayed voice states.
  `PATCH` and `DELETE /spaces/:id/members/:userId/voice` on a mirror return the origin's
  status and message, or `502` when it cannot be reached.
- **Clients** see a `federation: {origin_domain, origin_id}` field on a mirrored space
  and on each of its rooms, show "hosted on domain" from it, render remote members'
  handles with their domain, and accept `code@domain` wherever an invite code goes
  (invite page, pasted links, the "have an invite?" box). Managing a mirrored space
  needs no client changes: the same settings pages work, with the origin's answer. An
  invite link opened on an instance where the visitor has no account offers "continue
  on your instance": they name the instance their account is on (remembered for next
  time) and are sent to `/invite/<code>@<origin>` there, where they are logged in - so a
  plain link to a space on one instance works for someone whose account is on another.

What the origin does not do: it never trusts a mirror's permission decisions (a mirror's
local checks are a convenience), never lets one instance act for another's users, and
never accepts a mirror's claims about structure. What a mirror cannot do: read pre-join
history while the origin is down.

### End-to-end encryption across instances

The client builds the crypto engine's ids from the identity registry
(`web.strafe.chat/src/stores/federationIds.ts`), populated from the `home_domain` /
`origin_id` fields every participant now carries and the `federation` field on rooms.
On the server, `/devices/keys/query`, `/keys/claim` and `/send_to_device` split requests
by the domain in each `@id:domain` key: local users are answered locally, the rest is
forwarded (signed) to their home instance, which serves only its own users. The forwarded
request carries the asking user (`requester`), and the home instance answers for each of
its users only when the two share a room (or are friends, neither blocking the other),
exactly as it would for one of its own clients - a peer cannot enumerate device lists or
drain one-time-key pools of users its people have nothing to do with, and an instance
running an older version, which sends no `requester`, is refused with `403`. Inbound
to-device traffic is gated the same way, by the sender it names. Inbound
to-device traffic is stored for the local recipient with the sender's shadow id and pushed
with `sender_fid` so the recipient's engine keys the Olm session by the right name.

A client sends a room key once and then counts it as shared, so a lost one would leave every
message it opens unreadable on the other instance for good. `/to_device` is therefore tried
at once, while the sender waits, and goes to `federation_outbox` when the peer cannot be
reached. It goes there without a try when that peer has been behind for more than five seconds:
the peer may not know the room yet and would drop the key. Either way the key arrives before
the message it opens. The content is encrypted to the receiving device, and it is deleted
once the peer has it or after the outbox's 7 days. `relay_id` is the same on every try, and
a receiver that has already stored it answers `204` and does nothing.

A claim answers with every key it could take. A peer that did not answer is named in
`failures`, and a device whose key could not be read after three tries is left out; both get
the room key from the next message after a claim works. What was sent to a device in between
stays unreadable there, since nobody could encrypt the key to it.

Consequence for existing installs: enabling federation renames local users from
`@id:strafe.internal` to `@id:<domain>`. The crypto engine refuses to reuse an account
under a different name, so the client keys its local store and device id by the federated
identity (`<id>@<domain>`) and, the first time a browser connects afterwards, retires the
pre-federation device: its store is deleted, the device revoked, and a fresh one
provisioned (`lib/e2ee/machine.ts`, `migrateLegacyIdentity`). A recovery backup that still
names the retired device is ignored rather than restored. Peers re-share room keys on
their next message; history encrypted before that stays readable only where the old
sessions still exist. Do this once, before you have users who care.

To-device messages record the sender's federated id (`sender_fid`, migration 022) so the
REST poll and the gateway push agree on who an Olm session belongs to.

### Attachments and emoji

Attachment URLs are absolute (the nebula of the sender's instance), so they render on any
instance. Encrypted attachments are fetched with `fetch()` and decrypted client-side, which
needs the CDN to allow cross-origin reads: nebula's `CORS_ORIGINS` must be empty (any
origin) or include the other instances. A member writing into a space hosted elsewhere
uploads to their own instance, which claims the file when the origin accepts the message
(so the orphan sweep leaves it), keeps it when the origin's copy of the message comes back,
and deletes it with the message.

Custom emoji are referenced by id (`<:name:id>` in text, `custom:<id>` as a reaction) and
the client resolves an id it does not know through `GET /emojis/:id` on its own instance.
So that this works for an emoji from a space the reader's instance has never mirrored, every
message, edit and reaction that crosses instances carries `emojis: [{id, name, url,
animated}]` describing the custom emoji it uses, and the receiving instance records the ones
it does not know (under "no space of ours"); an emoji it already has - its own or a mirrored
space's - is never overwritten by a peer's description.

### Mentions in text

Message text is written with instance-local ids (`<@123>`), which mean nothing elsewhere:
the same person has a different shadow id on every instance. Text is translated at the
boundary - mentions go out as `<@@id:domain>` (the person's federated id) and are rewritten
to the receiver's local id on the way in, fetching a shadow for anyone not yet known. This
applies to every path text takes (relays, a mirror's writes to the origin and the origin's
answers, history and search pages), so a mention typed on one instance highlights the right
person on all of them. Role mentions already use the origin's role ids everywhere. In
end-to-end-encrypted rooms the server never sees the text; there the declared `mentions`
list (federated ids on the wire) is what crosses.

A system message's `system_payload` is translated at the same boundary. In `actor_id` and
`user_id` a user goes out as an FID, `thread_id` goes out as a room FID (`!id:domain`), and
the receiver maps them to its local ids, fetching a shadow when it has to. `message_id` and
keys it does not know stay as they are. What cannot be resolved stays as it came, which a
client shows as "Someone".

### Embeds

A bot's rich embeds travel as `embeds` on `POST /rooms/messages`, `PATCH /rooms/messages`
(the message's whole list, `[]` for none) and the history, pin and search pages, and on a
mirror's `POST` / `PATCH /spaces/messages` (where, as in a local edit, leaving the field out
keeps the embeds, `[]` clears them and a list replaces them). They go in their stored form:
`attachment://` already resolved to the sender's CDN URL, the image sizes the origin learned,
and no `type` or proxy URLs. Each instance serves every image not on its own CDN through its
own image proxy, so a reader's address never reaches the image's host or another instance.
Mentions in a description or a field value cross like message text, and custom emoji used in
an embed are described in `emojis`. The receiver holds what it gets to its own rules: the
same limits and URL checks as a local send, never an `attachment://`, none in an end-to-end
encrypted room or on a message that is not a bot's. The origin refuses a mirror's invalid
write with the local `400 invalid_embed` and its `path`; a relayed list that fails is dropped
and the rest of the message kept. An instance from before embeds sends none and ignores them.

### Webhook messages

A space's room webhooks live on its origin (the token URL is the origin's). A message one
posts relays on `POST /rooms/messages` and in history, pin and search pages with no `sender`
and two optional fields: `webhook` (`{id, name}`: the webhook's id on the origin and its
name) and `masquerade` (`{kind: "webhook", name, avatar}`: the name it posted as and the
avatar's source URL). A mirror accepts such a message only from the channel's origin and
never into a room it holds end-to-end encrypted, stores it under the webhook's id (as both
`sender_id` and `webhook_id`, so it never resolves to a user), holds the name to its own
reserved list (a name that fails becomes "Webhook", the message is kept) and serves the
avatar through its own image proxy. A mirror takes its word for whom the message mentions,
`@everyone` and roles included: a webhook is nobody's member there, and whether it may was
settled at the origin (`mass_mentions`). One posted without notifications (bit 12 of `flags`)
notifies nobody on a mirror either. Edits keep the identity (`PATCH /rooms/messages` carries
none); deletes are as for any message. Managing webhooks is the origin's alone for now: a
mirror refuses `POST /rooms/:id/webhooks` with `409 managed_on_origin`.

### Announcement rooms and forwards

An announcement room (`announcement: true` on its room, which travels on the space snapshot
and room updates) is a text room other spaces follow; what someone publishes reaches them. The
instance hosting the room keeps who follows it. A follow is a follower webhook in the
following room, which lives with that room's space: on the follower's own instance. When
someone follows a room of a space their instance mirrors, it makes the webhook and registers
it with the host: `POST /announcements/follow {room, user, webhook}` (the host checks the
user can see the room and is the requester's own; refused, the webhook is removed again).
Deleting the webhook sends `POST /announcements/unfollow {room, webhook}`.

Publishing is done on the host; a mirror's member asks with `POST /spaces/crosspost {room,
message, user}`. The host sends each follower instance one `POST /announcements/deliver
{op, room, space, message, space_name, room_name, icon, content, embeds, attachments,
webhooks}`: `op` is `create`, `update` (the original was edited), `delete` (it was deleted)
or `gone` (the room stopped being an announcement room, or was deleted: remove these
follower webhooks). `content` has its mentions already written out as names; the embeds are
in wire form. The receiver posts or changes copies only through follower webhooks that follow
that room on that host, never anyone else's, and serves the icon through its own image proxy.
Copies are ordinary webhook messages in the following room and reach that room's own
mirrors as such, with `masquerade.kind: "follow"`.

A message's `flags` (1 published, 2 a published copy, 16384 a forward), its `reference`
(`{type, space, room, message}`, the original as its host names it) and a forward's
`snapshot` travel on `MessageEvent`; an edit relay carries `flags`, from which a mirror takes
only the published bit. A forward into a channel hosted elsewhere is built by the sender's
own instance from what its user could read, and travels on `POST /spaces/messages` as
`snapshot` + `reference`. Forwards into end-to-end encrypted rooms are inside the ciphertext
and nothing on the wire knows them.

### Bridged messages

Bridges (masquerade: a bot copying a room to and from another platform, posting as the people
there) live on the space's origin too, driven by a bot that is a member. A bridged message
relays with the bot as `sender` and `masquerade` of kind `bridge`: `{kind, name, avatar,
colour?, bridge: {id, name, platform, platform_name?, puppet_id, external_bot?,
profile_url?}}` - the origin's bridge id and the puppet (the bridged person's stable id on
that bridge), never their id on the other platform. A mirror keeps the masquerade only from
the channel's origin and only in a room it holds in plaintext, holds the name to its own
reserved list (a name that fails becomes "Bridged user") and serves the avatar through its
own image proxy; anything else and the message is stored as the bot's. A bridged person's
reaction relays on `/rooms/reactions` (and `/delete`) with `puppet: {bridge_id, puppet_id,
name, avatar?, platform, platform_name?}` in place of `user`, accepted only from the origin;
the mirror stores it under the puppet id and remembers the name for its reactor lists. The
`bridge_created` / `bridge_deleted` notices are ordinary system messages. What a mirror does
not get yet: the rooms' bridge summaries (its rooms show no "Bridged" badge, the notice is
the only sign) and management, which is the origin's alone (`409 managed_on_origin`).
Members of other instances are left out of every bridge's feed - their own instance's
privacy settings cannot be read from the origin, so their messages are never copied out
until consent forwarding exists.

### Discover across instances

Every instance serves the spaces and bots it lists at `GET /discover` and asks each peer for theirs
on a 15-minute timer, keeping the last answer until the next round. The directory is pulled,
not pushed: nothing has to be relayed, retried or deleted in a fan-out, a peer that is down
only means a slightly stale card, and the instance that hosts a space stays the only
authority on whether it is listed at all.

A peer's cards sit on the same Discover page as the local ones, each badged with the
instance that hosts it, and the page can be narrowed to this instance. Joining one goes to
the origin (`POST /spaces/join_listed`), which checks for itself that the space really is
listed and shared before adding the member - a peer holding a card from before the managers
changed their mind gets a plain "not listed", not a way in. From there it is an ordinary
mirror, exactly as an invite join would have built.

Sharing is per listing and on by default (`federate_opt_out` on the listing); operators can
turn the whole exchange off with `DISCOVER_FEDERATION=false`, which also makes this instance
answer `GET /discover` with nothing and refuse every listed join. A space that lets in only some instances (see "Spaces across instances") is listed only to
those. Only approved
listings are shared: a pending or declined application never leaves the instance. A bot's card
opens the asker's own consent screen (see "Bots of another instance"), and the bot's home
checks again that it is public. What a peer stores is capped at 100 spaces and 100 bots per
instance, and every text field is
clamped on arrival.

### Policy

`FEDERATION_ALLOWLIST` (when non-empty, the only peers) and `FEDERATION_BLOCKLIST` apply to
both directions. `GET /federation/peers` (session auth) lists instances seen so far.
`FEDERATION_STATIC_PEERS` and `FEDERATION_ALLOW_INSECURE` exist for development only.
`FEDERATION_MEMBER_PAGE` (default 1000, at most 1000) is how many members go in one page
when another instance builds or resyncs a mirror of a space hosted here.

### Mixed versions

Instances upgrade on their own schedule. Everything added to the wire is optional: an older
peer ignores it, and absent means unchanged. Nothing breaks across versions, but a fix only
takes effect where the instance that has to act on it is new enough.

**Both sides have to be upgraded for:**

| Behaviour | With an older origin | With an older mirror |
| --- | --- | --- |
| A room synced to a private Section stays hidden (`permissions_synced`) | Never sent, so the mirror keeps its value and the room shows there | Ignored, so the room shows there. Heals on the first resync once both are up |
| Voice states in a space's rooms stay correct | No relays for space rooms and no pull (`404`, asked again after an hour): the mirror knows what join replies told it, ghosts included | Relays apply, so whoever leaves is cleared, but it never pulls, so a lost left stays a ghost |
| Moderating voice from a mirror (`voice.moderate`, `voice.disconnect`) | The moderator gets `400` "unknown action" | Acts on its own copy, as before: `409` when that copy does not list the target, otherwise a change the origin never hears of |
| Stage rooms (`stage` on rooms; `speaker`, `hand_raised_at` and `invited_to_speak` on voice states; `voice.stage`) | Not sent: an older origin has none. One made from the mirror comes out as an ordinary voice room, since the origin does not know the field | The room shows as an ordinary voice room. Its people arrive in the audience like everyone, since the origin mints the token, but can only listen: they cannot raise a hand, answer an invitation or moderate |
| A moved member follows the move (`moved_to`) | Not sent | Ignored: the member is dropped from the call instead |
| A mirror sees calls already running when it joins or resyncs (`voice_rooms`) | Not sent | Ignored |
| A leave cannot end a newer join (`session_id`) | Not read | Not sent, so a leave ends whatever is there, as before |
| Automod and birthday settings cross; its members get birthday greetings | Not sent, so the mirror has no birthday room and greets nobody | Ignored, with the same result, as before |
| A mirror shows refusals properly | Automod and similar refusals arrive as `500`, which a current mirror reads as the origin being unreachable: `502` | Status and reason pass through; the extra fields are ignored |
| Notices name people and threads (`system_payload` ids) | Plain ids stay as they came and read "Someone" | Stores the FIDs verbatim, with the same result |
| A room webhook's messages appear (`webhook` + `masquerade`, no `sender`; only ever from the space's origin, which holds its webhooks) | Not sent: an older origin has no webhooks | Refused (`400`, no sender): they do not appear there, live or in history pages |
| A room webhook's `@everyone`, `@here` and role mentions notify the mirror's members, and one posted silently (bit 12 of `flags`) nobody | The flag is not sent: a silent message notifies whom it names | They notify nobody there; a silent message notifies whom it names directly |
| A bridged message shows the bridged person (`masquerade.kind = "bridge"` beside the bot's `sender`) | Not sent: an older origin has no bridges | Ignored: shown as the bot that drives the bridge |
| A bridged person's reactions (`puppet` in place of `user` on `/rooms/reactions`) | Not sent | Refused (no user): its counts miss them |
| Bridge notices (`bridge_created` / `bridge_deleted`) | Not sent | Stored like any system message; an older client shows a generic notice |
| A key for an instance that is down waits for it, and one that arrives twice is stored once (`relay_id` on `POST /to_device`, sent by either side) | An older sender does not queue it, so a key sent while the other side was down is lost. An older receiver ignores `relay_id` and stores a repeat, which the device drops | The same |
| Announcement rooms (`announcement` on rooms, `/spaces/crosspost`, `/announcements/*`) | Not sent: an older origin has no announcement rooms; following or publishing from the mirror answers `404` | Ignored: the room shows as a plain room there, nobody on it can follow or publish, and deliveries to it are refused (`404`) and dropped after the outbox's retries |
| Forum and link rooms (room types `7` and `8`; `link_url`, `forum` and `post` on rooms) | Not sent: an older origin has neither | Stored without the new fields; its clients list only text and voice rooms, so a forum, its posts and a link room are not shown there |
| Making a forum or link room from a mirror with its settings (`link_url` and `forum` in `room.create`) | Not read: the link room is refused (`400`, no address) and the forum starts with the default settings | Not sent, with the same result. Both can be changed afterwards from either side |
| Forwards and published copies show as such (`flags`, `reference`, `snapshot`) | Not sent | Ignored: a forward reads as an empty message, a copy as an ordinary webhook message |
| `@here` notifies only those online (bit 22 of a message's `flags`; `mention_here` on `/spaces/messages`). Each instance judges its own people | Notifies everyone, as `@everyone` does | Likewise, for its own people |
| An edit changes who a message mentions, and the badges with it (`mentions`, `mention_roles`, `mention_everyone` on `PATCH /rooms/messages`; those and `mention_here` on `PATCH /spaces/messages`, for an encrypted message) | Not sent: the copy goes on mentioning whom it did | Ignored: its people keep the badges and highlights the message first gave them |
| Moderator notes (`note.*` in `/spaces/manage`; kept at the origin only, never stored on a mirror) | `400` "unknown action": the mirror's moderators are told the instance does not support it | Its moderators cannot read or write them |
| Ban appeals (`/spaces/bans/*`, `appeal` in `bans.list`, `member.appeal_deny`) | The routes are missing (`404`): its bans cannot be appealed, and a refused join only says so | Its people cannot send one, and its moderators do not see the appeals in the ban list |
| Timeouts (`POST /spaces/timeouts`, `timeouts` in the snapshot, `timeout.*` in `/spaces/manage`) | Not sent, and `400` "unknown action": the mirror's moderators are told the instance does not support it | Its people are held to them all the same, but learn it only from the refusal; its moderators cannot time anyone out |
| Automod rules on words and links (`automod.*` in `/spaces/manage`; `notice` and `until` in a refusal, `automod_warning` in the answer to a message) | `400` "unknown action": the mirror's managers are told the instance does not support it | Its people are held to them all the same and get the reason in English; they are not told of a warning. Its managers cannot see the rules |
| Which instances a space lets in (`federation_policy`, `federation_instances` in `SpaceInfo`, `space.patch` and an invite's preview, `closed` in the preview, `instances.*` in `/spaces/manage`) | Lets in everyone, as before. Changing it from the mirror is refused, saying the space's instance does not support it | Its people are held to it all the same, but learn it only from the refusal. Its managers can neither see nor change it |
| Age restrictions (`age_restricted` on rooms, in `SpaceInfo`, `room.create`, `room.patch`, `space.patch` and an invite's preview). Each instance judges its own people | Not sent: an older origin has none. Setting one from the mirror is refused, saying the space's instance does not support it | **Its members under 18 see these rooms**, and its people can join a marked space at any age; its adults are not asked first |
| Edit history (`edit_history` in `SpaceInfo` and `space.patch`, `POST /spaces/messages/edits`) | Keeps nothing. Turning it on from the mirror is refused, saying the space's instance does not support it | The origin keeps its members' earlier versions all the same, but **they are not told so when they edit**, and cannot read them |
| Message retention (`retention_days` in `SpaceInfo`, `space.patch`, on rooms and in `room.update`) | Deletes nothing by itself. Setting it from the mirror is refused, saying the space's instance does not support it | Messages are deleted there as well, one by one, but **its people are not told in the room that this happens** |
| Spoiler rooms (`spoiler` on rooms, in `room.create` and `room.patch`) | Not sent: an older origin has none. Setting one from the mirror is refused, saying the space's instance does not support it | An ordinary room: its people are not asked before it opens |
| Bans that lift themselves (`member.tempban`; `expires_at` in `bans.list`, `until` in `/spaces/bans/own`) | `400` "unknown action", and nobody is banned | They lift all the same; its moderators and the banned person do not see when |
| Who is in a thread (`POST /spaces/threads/members`, `thread_members` in the snapshot, `thread.*` in `/spaces/manage`) | Not sent, and `400` "unknown action": joining and leaving change the mirror's own copy only, as before, and someone added to a private thread at the origin does not see it on the mirror | The relays are dropped (`404`): its people see a private thread only with Manage Threads, and get no notifications from threads they did not join there. The snapshot heals that at the first resync once it is upgraded |
| Space events (`POST /spaces/events`, `events` / `events_complete` in the snapshot, `event.*` in `/spaces/manage`) | Not sent: an older origin has none, and creating one from the mirror is refused, saying the space's instance does not support it | The relays are dropped (`404`): its people do not see the events. The snapshot heals that at the first resync once it is upgraded |
| Using a bot's commands (`/bots/commands`, `/interactions`; between the person's instance and the bot's) | Needs both of those two. The bot's commands are not listed, or using one says that its instance does not support it yet. An older origin has no settings, so everyone gets the commands' defaults, and it leaves out who used what on the answer | An older mirror's people see no commands, and the answers as ordinary messages |
| Buttons and menus on a bot's message (`components`), and pressing them (kinds `3` and `5` of `/interactions`) | An older origin drops them: only the bot's own instance shows them. Pressing needs the person's instance and the bot's | Its people see the message without them |
| Using a bot in an end-to-end encrypted room | It refuses the bot's answer, and the person is told that the bot could not answer. A private answer works. With an older home of the person or the bot, the command is refused (`room_encrypted`) | The answer is refused there: its people do not see it, live or in history pages, and the rest of the room is as before |
| Adding a bot that lives on another instance (`/bots/*`, `application` in `bot.install`) | Refused, and said so: the space's instance does not support it yet. An older home of the bot likewise | Its people cannot name such a bot; it can still host one's space or show the bot as a member |
| Bots in a mirrored voice room | Works: the origin sees one more member of the bot's instance | An older home of the bot refuses it (`403 bot_voice_room`), as before |
| PMs with a bot of another instance (`/rooms/bot_pm`) | Between the two accounts' instances, whichever is older: the newer one answers `502`, saying the other does not support it yet, and creates nothing; the older one refuses its own bots and people (`403`) | The same |
| Bots on Discover (`bots` in `GET /discover`) | Not sent, so its bots are not shown | Ignored |
| What a bot says about itself (`about`) and asks for (`GET /bots/:id`) | An older home of the bot does not send it: clients say that its instance does not say | Ignored |
| Bots in a space's settings (`bots.list`, `bot.reports.dismiss`), and reports to its managers (`bot.report`) | `400` "unknown action": the mirror's managers are told it could not be loaded, and a report reaches only the reporter's own administrators | Its managers do not see them, and its members' reports reach only their own administrators |
| Telling a bot's or person's home about a report (`/bots/report`, `/users/report`) | An older home answers `404`: the report is dropped there and stays with the reporter's own administrators | Not sent |
| Blocking one account of a peer | Needs nothing from the other side: only the blocking instance acts on it | The same. An older instance can block only bots, or a whole peer |
| Permission bits 31 and up written from a mirror (Manage Webhooks, Masquerade, Manage Events: `permissions_full` / `allow_full` / `deny_full` beside the numbers in `role.create`, `role.update`, `override.put`, `bot.install`) | Not read: an older origin has neither bit, and takes the number as before | Not sent: its numbers are read as the legacy 31-bit form, which keeps the role's or override's stored bits above bit 30, so an older mirror never strips them |

For connections (the accounts elsewhere on people's profiles) the two sides are the account's
home and the instance showing its profile, which asks the home `POST /users/connections` with
the viewer; the home answers with what that viewer may see and nothing is copied. With an
older home the route is missing and the profile shows no connections; an older viewing
instance never asks.

Recent activity (the games someone played in the last 14 days, on their profile) works the
same way: the instance showing the profile asks the account's home
`POST /users/recent-activity` with `{user, viewer}`, and the home answers with names and times
only if that viewer is a friend or shares a space, the account turned recent activity on, and
the viewer is the asking instance's own user. Nothing is copied or relayed; the asking instance
keeps the answer five minutes and adds game details from its own IGDB lookup. With an older
home the route is missing and the profile shows none; an older viewing instance never asks.

A song (`listening` on a relayed presence) needs both sides: an older home never sends it, and
an older receiver ignores the field, so its users see the game, or the status, and no song.

For account deletion the two sides are the deleted account's home and every other instance:

| Behaviour | With an older peer receiving | With an older home sending |
| --- | --- | --- |
| A deleted account's shadow is forgotten (`POST /users/delete`) | `404`, so the entry is dropped from the outbox: the shadow keeps its old name until that peer upgrades (and is never told again). Friendships, requests and space memberships are still torn down by the relays that went before | Never sent: the shadow stays as it was |
| A deleted author in history (a `deleted` profile) | The flag is ignored: a profile from the home blanks the shadow's name (an empty name); from a third instance the home answers `404` and the message is dropped from that page, as before | The sender is left out, so a current mirror drops those messages from history pages, as before |

So a new mirror behind an older origin gets none of these fixes and keeps the old behaviour.
A new origin's relays do clear people who leave from an older mirror's copy (only a lost left stays a ghost
there), but that mirror still shows rooms synced to a private Section.

**The origin alone is enough for** narrowing relays to peers with a viewer, voice relays for
space rooms (older mirrors already accept them), ending a call when its room or space goes,
the relay order of moved and deleted rooms, and `404` for a deleted space.

**The mirror alone is enough for** scoping its own gateway events to viewers, letting an
origin's refusal stand rather than serving the local copy, role-mention badges, keeping
uploads made from a mirror, and treating a peer refusal as "this space is gone".

## Not covered (yet)

- **Spaces, the rest of it**: a mirror that cannot reach the origin serves only the
  history it has seen; when the last local member leaves, the mirror and its local copy
  of the history are dropped; a mirror holds at most 100,000 members. A peer that lost its
  last viewer of a room keeps the messages it stored, and edits and reaction changes stop
  reaching that copy; only deletes still arrive. A former member from a third instance that
  has no shadow on the origin, and whose home cannot be reached, is dropped from a history
  page.
- **Read receipts** are not relayed, and presence reaches remote friends and instances
  sharing a space only (not people who merely share a PM).
- **Several API replicas** share the outbox through a per-peer lease in Redis: one replica
  drains a peer's queue at a time, in order, and lets go when it is empty. Before each send
  and each delete the worker renews the lease with a check that fails if it lapsed even
  briefly, and each send must end ten seconds before the lease could pass to another
  replica, so a holder that stalls past the lease (a minute) and resumes drops what it read
  and sends and deletes nothing more. If Redis cannot confirm the lease, delivery waits.
  What is left: a request already on the wire when its sender stalled can still reach the
  peer after the next holder's sends (at most once per stall, and within the five-minute
  signature window), which shows as a repeated or late relay; receivers are idempotent
  for messages, rooms and reactions.
- **Media proxying**: attachments are loaded directly from the origin CDN, which exposes the
  reader's IP to that instance. Embed images already go through the reader's instance's own
  image proxy (see Embeds); attachments could go the same way.
- **Key gating** on the S2S key endpoints is by signature only (any allowed instance can
  query/claim keys for your users), matching what Matrix does; a stricter "must share a
  room" check is possible with the mapping tables.
- **Account migration** between instances (Mastodon's "move") is not built; see the project
  tracker.

## Files

- `equinox/internal/federation/` - the engine: identity parsing, signing key, discovery,
  signed client, request-verifying middleware, mapping repository, outbound relays
  (`outbox.go`: the durable per-peer queue), inbound handlers; `spaces_peers.go` holds
  the instance list of a space and the paged member sync.
- `equinox/internal/modules/{rooms,messages,devices,users,relationships,spaces,voice}` -
  small `Federator`/`KeyRouter` hook interfaces the engine implements; nil when federation
  is off. `spaces/federation.go` holds the mirror side (building and updating a mirror),
  `federation/spaces.go` the wire types and both directions of the space protocol;
  `voice/mirror.go` holds a mirror's copy of a call (the pull and everything that applies
  an origin's answer), `federation/voice.go` its wire types and relays.
- `equinox/migrations/021_federation.cql` - shadow-user columns and mapping tables;
  `035_federated_spaces.cql` - space mappings and the space peer list;
  `036_federation_outbox.cql` - the relay outbox and the peer failure marks.
- `web.strafe.chat/src/stores/{instance,federationIds}.ts`, `src/lib/e2ee/constants.ts` -
  client-side identity.
- `deploy/` - production compose, Caddyfile, env template, runbook.
