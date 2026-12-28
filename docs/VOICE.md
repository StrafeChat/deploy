# Voice and video

Calls in PMs and group PMs, and the voice rooms of a space, run on a self-hosted
[LiveKit](https://livekit.io) server. LiveKit only carries media; the API owns everything
that decides *who is where and what they may do*. The media itself is end-to-end
encrypted, so the SFU forwards ciphertext it cannot read - see
[End-to-end encryption](#end-to-end-encryption). This document is the map.

## Pieces

| Piece | Where | Job |
| --- | --- | --- |
| LiveKit SFU | `deploy/docker-compose.yml` → `livekit`; root `docker-compose.yml` for dev | WebRTC media routing, participant tracking, webhooks |
| Voice module | `equinox/internal/modules/voice` | Tokens, voice states, permissions, moderation, PM call ringing, webhook + reconciler |
| Call keys | `web.strafe.chat/src/lib/e2ee/callKeys.ts`, `lib/voice/e2ee.ts` | Per-sender media keys, Olm-distributed; the LiveKit key provider |
| Gateway | `equinox/cmd/stargate` | Puts current voice states and calls in `READY`; relays `VOICE_STATE_UPDATE` / `CALL_*` |
| Client store | `web.strafe.chat/src/stores/voice.ts` | The LiveKit connection, audio context, mic pipeline (RNNoise in `lib/voice/rnnoise.ts`), self controls, per-user volume, speaking, ringing |
| Client UI | `web.strafe.chat/src/components/voice/` | Stage (tiles + controls), dock, sidebar rows, per-user menu, incoming call |

## Configuration

The API needs three variables; without them voice is off and every call control is
hidden (`GET /` → `features.voice.enabled`):

```
LIVEKIT_URL=wss://chat.example.com/livekit     # what browsers connect to
LIVEKIT_INTERNAL_URL=http://livekit:7880       # server API; defaults to LIVEKIT_URL with ws->http
LIVEKIT_API_KEY=...
LIVEKIT_API_SECRET=...                         # 32+ characters
```

The compose deployment generates the key pair in `setup.sh`, proxies the signalling
WebSocket through Caddy at `/livekit`, and publishes the media ports straight from the
LiveKit container: `7881/tcp` (ICE over TCP), `50000-50200/udp` (media), `3478/udp`
(built-in TURN). LiveKit discovers its public IP through STUN; `LIVEKIT_NODE_IP` pins it.

More LiveKit nodes can share the load (deploy README, "More LiveKit nodes"): they join
through a Redis of their own (`livekit-redis`, profile `voice-cluster`), LiveKit places each
room on one node, and a client signalling through the instance's node is relayed to the
hosting node over that Redis - so `LIVEKIT_URL` and `LIVEKIT_INTERNAL_URL` stay the
instance's, and the server API answers for every node's rooms. A node that dies takes its
rooms with it; clients may reconnect and recreate rooms on another node. Reconnect timing
and Strafe client E2EE recovery are not guaranteed by this deployment configuration.
The bundled node is still the single signalling/API entry point, and the shared Redis
is another single point of failure. See the README for draining and availability limits.

## Data model

A **voice state** (`voice.State`) is one user in one voice room - Discord's VoiceState:
self mute/deaf, moderator mute/deaf, camera and screen flags, `suppress` (no Speak
permission), `priority_speaker`, `connected`, and a `user` summary so clients can draw
a tile without a member fetch. A user is in at most one voice room across the instance;
joining another leaves the first.

States live in Redis (`voice:room:<id>` hash, `voice:user:<id>` pointer, `voice:rooms`
set) - they describe running connections, nothing that should outlive them. PM / group
PM calls add a `voice:call:<room>` object with who started it and who is still being
rung.

A state is written when a token is issued, confirmed (`connected`) by LiveKit's
`participant_joined` webhook, updated by `track_published`/`track_unpublished` (camera
and screen flags are LiveKit's word, not the client's), and removed by `participant_left`,
`room_finished`, an explicit leave, a moderator, the room or its space being deleted (which
ends the call), or the reconciler (every 30 s, drops states LiveKit no longer backs after
a 45 s grace).

LiveKit identities are `<user id>.<session id>`; the session part is fresh per join so a
late `participant_left` from an earlier connection cannot remove a newer state. LiveKit
rooms are named `strafe_<room id>`.

## Permissions

Eight room-scoped bits in `permissions/bits.go`, mirrored in
`web.strafe.chat/src/lib/spacePermissions.ts`:

| Bit | Meaning |
| --- | --- |
| Connect | Join the room at all |
| Speak | Publish a microphone; without it the state is `suppress`ed. In a stage: raise a hand, be invited, be on stage |
| Video | Camera and screen share (with its audio) |
| Use voice activity | Otherwise the client must use push to talk (client-enforced, as on Discord) |
| Priority speaker | Others are ducked while they talk (client-side ducking) |
| Mute members / Deafen members | Server mute / deafen people in the room. Mute members also runs a stage |
| Move members | Move people between voice rooms, and disconnect them |

`@everyone` gets Connect, Speak, Video and voice activity by default. Existing spaces
were backfilled once at startup (`spaces.BackfillVoicePermissions`, tracked in the
`data_migrations` table). PMs and group PMs need no permissions.

Speak, Video and moderator mute/deafen are enforced by LiveKit, not just the client: the
join token's `canPublishSources` and `canSubscribe` follow the permissions and the
state, and `UpdateParticipant` changes them live when a moderator acts. A server-muted
member cannot re-publish a microphone; a deafened one receives no tracks.

Voice rooms also carry a **user limit** (0-99; Move members bypasses it) and an
audio **bitrate** (8-384 kbps, default 64) - `PATCH /spaces/:id/rooms/:roomId`.

## Inactive voice room

A space can name a voice room for inactive members and a timeout (`afk_room_id`, `afk_timeout`; 0
means it was never chosen and counts as 5 minutes). **Each client moves itself**
(`web.strafe.chat/src/lib/voice/inactive.ts`): after the timeout without speaking, sharing a camera
or screen, or using the app, it joins that room as if its user had picked it, and the dock offers
the way back.

- LiveKit cannot enforce this. Neither its webhooks nor its server API say who is speaking, and
  having clients report it would give the instance a record of when everyone talks. So the API only
  ever sees a join, and a client that does not do this (an older one, a bot) simply stays.
- Because it is an ordinary join, permissions, the user limit and a space hosted on another instance
  need nothing extra. A client that may not connect there, or finds it full, stays where it is.
- Stages are left alone: their audience is meant to be silent.

## Stage rooms

A stage is a voice room with `rooms.stage` set (`voice/stage.go`): a flag beside room type 4, as
an announcement room is one beside type 3, so a client or an instance that does not know it sees a
voice room in which it may only listen. It is chosen when the room is made and never changes.

- **Everyone arrives in the audience**, the owner and the moderators too: `suppress` is set and the
  token publishes nothing, so LiveKit enforces it whatever the client does. `speaker` marks who is on
  stage; `Speak` and `Video` still apply there, and losing Speak ends it.
- **Whoever holds Mute members in the room moderates.** They bring up someone who raised a hand
  (`hand_raised_at`, first come first), invite someone who did not (`invited_to_speak`, which that
  person accepts or declines), move people back and go up themselves. There is no permission of its
  own. Done to someone else it is in the space's audit log as `member_stage`; taking a hand down is
  not. The owner can be invited but not sent back down by anyone else.
- **Nobody's microphone opens because of someone else.** People go up muted. A bot has nobody to ask
  and goes straight up, unmuted.
- A speaker whose connection drops keeps their place for two minutes, muted on return
  (`voice:seat:<room>:<user>`). Leaving, or being moved or disconnected, gives it up.
- Two changes to one person's state (a moderator and the person, a webhook and a permission change)
  are serialised with a short lock in Redis, because LiveKit is told what the state says. What a
  participant may publish is pushed again when they connect, so an older token cannot bring back a
  microphone a moderator has since taken.
- **The audience hands out no media keys**: nothing is encrypted with them, and in a full stage every
  arrival would have everyone writing to everyone. Going up hands the key out before publishing.
- There is no size limit beyond the room's own user limit (0 for none). Every listener is a LiveKit
  subscriber and one more recipient of each speaker's key on each membership change, so what a stage
  costs grows with speakers times audience.

## HTTP API

| Route | Notes |
| --- | --- |
| `POST /rooms/:id/voice/join` | `{self_mute?, self_deaf?}` → `{url, token, room_name, state, states, bitrate, call?}`. Leaves any other room first. Same room again re-issues the token. |
| `POST /voice/leave` | |
| `PATCH /voice/state` | `{self_mute?, self_deaf?, self_video?, self_stream?}` |
| `GET /rooms/:id/voice/states` | `{states, call}` |
| `PATCH /rooms/:id/stage/:userId` | `{hand_raised?, speaker?}` - stage rooms; `@me` or, for a moderator, anyone there; audited when it is someone else |
| `POST /rooms/:id/call/ring` | `{user_ids?}` - group calls; everyone not yet in it when omitted |
| `POST /rooms/:id/call/decline` | Stops ringing the caller on every device |
| `PATCH /spaces/:id/members/:userId/voice` | `{mute?, deaf?, room_id?}` - each needs its permission in the target's room; audited |
| `DELETE /spaces/:id/members/:userId/voice` | Disconnect (Move members); audited |
| `POST /voice/webhook` | LiveKit → API, verified by LiveKit's signature |

In a space hosted on another instance, the two moderation routes and the stage route act at the origin and
return its status and message, `502` when it cannot be reached.

## Gateway events

- `VOICE_STATE_UPDATE` - a full state; with `left: true` for a leave (and `moved_to`
  when a moderator moved them, which is the client's cue to rejoin there). Space rooms:
  on the space channel when nobody is kept out of the room, otherwise on the room's own
  channel, which the gateway lets only its viewers subscribe to - so who is in a private room
  reaches no one else, and no member list is read per event. The state's own user also hears
  it on their channel, because someone who just lost View still needs their left. Where a
  moved user went is the destination's occupancy: it is in the room's event only when
  everyone may see the destination, and otherwise goes to the moved user alone, first. PMs:
  to each participant.
- Losing View of a voice room while connected to it ends the connection, as on Discord: the
  instance hosting the call disconnects them (a mirror hears the leave from it).
- `CALL_CREATE` / `CALL_UPDATE` / `CALL_DELETE` - PM calls: started (rings the others),
  ringing list changed (`rerung: true` restarts the ringtone), ended. To each participant.
- `READY` carries `voice_states` and `calls` for every room the user can see.

PM rooms also get `call_started` / `call_ended` system messages.

## Client notes

- One `AudioContext` per call, at 48 kHz, carries both directions: the microphone
  pipeline captures into it and LiveKit mixes remote audio out of it (`webAudioMix` with
  our context; LiveKit keeps a muted `<audio>` element per track underneath, which is
  what feeds Chrome's echo canceller its reference). It is created - or resumed -
  *synchronously inside the click that joins*, because that is the only moment browsers
  that gate audio behind a gesture let one start; created later, after the join request
  returned, it would sit suspended and the call would be silent until a tap. Between
  calls it is suspended, and a rejoin nobody clicked for (a moderator move, a reconnect)
  reuses it.
- The microphone is published through a Web Audio pipeline (`lib/voice/micPipeline.ts`):
  input gain → noise suppression → level meter → gate → the track LiveKit sends. Push to
  talk, the manual sensitivity threshold and self-mute drive the gate, so nothing is
  renegotiated when you press a key. Capture-time options (device, suppression, echo
  cancellation, gain control) cannot be changed on a running track, so changing one
  rebuilds the pipeline and republishes.
- **Everything that publishes or unpublishes the microphone goes through one queue**
  (`queueMicWork` in `stores/voice.ts`), the join's first publish included. Two
  overlapping rebuilds each unpublish what they find and publish their own track, which
  leaves a publication nobody is tracking: still transmitting, invisible to the UI, and
  out of reach of mute — the call looks muted while the far end still hears you. A
  request made while a rebuild is already queued folds into it, since a queued rebuild
  reads the settings when it runs. Unpublishing goes by track *source*, not by the
  publication being held, so a session that has already grown a stray microphone heals on
  the next change; mute likewise applies to every microphone publication, not just the
  tracked one. Opus DTX is off: with it the encoder stops between words and the far end fills
  the gaps with generated comfort noise, so the noise floor audibly switches on and off
  around speech (a breathing, pulsing sound). The closed gate sends digital silence,
  which Opus VBR encodes in a few bytes a frame, so continuous frames cost nothing.
- **Noise suppression is RNNoise** (`lib/voice/rnnoise.ts`), Xiph's recurrent-network
  suppressor, shipped with the client as a WebAssembly asset and run in an AudioWorklet
  on the user's device - nothing about the microphone leaves the browser, which is why it
  is the default over the cloud suppressors Discord licenses. It needs the 48 kHz context
  above and adds ~27 ms of latency. The browser's own suppression is a setting
  (`browser`), as is none (`off`); RNNoise replaces the browser's rather than stacking on
  it, since two suppressors in a row eat consonants. The settings page's mic test runs
  the same pipeline, so its meter shows what others hear. There is a toggle on the call
  controls and in the dock too: it switches between off and whichever suppressor settings
  last chose, and rebuilds the microphone pipeline live, because suppression is applied
  at capture and cannot be changed on a running track.
- **Screen share quality is chosen per share** (`lib/voice/screenShare.ts`): 720p / 1080p
  / 1440p / Source, at 15, 30 or 60 fps, defaulting to 1080p30 and remembering the last
  choice. The browser's own "what do you want to share" dialog has no quality controls
  and cannot be extended, so the picker opens first and the choice becomes both the
  capture constraints and the publish encoding - the constraint decides what is grabbed,
  the encoding what LiveKit may spend sending it (1.5-9 Mbps depending on the pair), and
  a high frame rate under a low ceiling only looks smeared. 15 fps also switches the
  content hint to `detail`, which holds text sharp at the cost of motion.
- The **dock** (`VoiceDock.tsx`) is laid out the way Discord's is: the connection status,
  noise suppression and hang up share the top line, the room sits on its own line so a
  long name is readable, then the avatars of *everyone else* in the call (your own is
  left out - you are the user area directly below it), then camera and screen share as
  two wide buttons. On mobile it is portaled to `document.body`: AppShell's swipe track
  is `transform`ed, and a `position: fixed` child of a transformed ancestor is laid out
  against that box, which stretched the dock across the full 200vw track.
- Deafen implies mute (Discord semantics); per-user volume and "mute for me" are local,
  persisted in `localStorage`. Volumes are Web Audio gains, so up to 200%.
- **Voice statistics** (`lib/voice/stats.ts`, the popover behind the dock's status line and
  the stage's wave button) read WebRTC's `getStats()` per track: transport (UDP/TCP, relay),
  round trip, what we send, and per person loss, jitter, concealment and video fps. Loss
  and concealment at zero with audio that still sounds bad means the problem is acoustic
  (two devices in one room feeding each other, a suppressor eating speech), not the
  network.
- Speaking rings are worked out on each device (`lib/voice/speaking.ts`), not taken from
  LiveKit's active-speaker updates, which arrive every 400 ms after smoothing and lit a
  ring half a second or more late. A browser measures each remote microphone with an
  analyser in its playback chain (the decrypted audio it plays); the phone app reads the
  receivers' statistics, and also keeps LiveKit's list in case those report nothing; your
  own ring follows your microphone level while it is actually sending. A ring lights
  within one poll (100 ms, 150 ms on a phone) and holds 350 ms through pauses. Nothing is
  sent anywhere for this. A priority speaker ducks everyone else; the ducking is released 700 ms after they
  stop, because speaker detection flips on every breath and following each flip pumped
  the others' volume.
- Camera and screen tracks are attached straight to `<video>` elements in the tiles. The
  stage measures its tile area and gives every tile an exact 16:9 size that fits
  (`fitTiles` in `VoiceStage.tsx`) - a CSS aspect ratio alone ignored the height and let
  tiles run over the controls on short stages.
- Because the audio context starts in the join click, playback needs no second gesture.
  The "click to enable" banner on the stage is the last resort for a browser that still
  refuses (an autoplay setting that blocks even after a click, iOS Low Power Mode for
  video); its click resumes the context and calls LiveKit's `startAudio` and
  `startVideo` inside the gesture. Nothing on a web page can bypass those settings.
- A page that reloads or closes simply drops the LiveKit connection; the webhook removes
  the state. A LiveKit disconnect we did not initiate waits briefly for the server's
  word (moved? removed?) before acting.
- Voice states come from the server, but a gateway event can be late or lost, above all
  one relayed between instances, and whoever is listed stays a key recipient. So while in a
  call, LiveKit's `ParticipantDisconnected` takes that exact identity off the lists after
  3 s; it does not count during our own full reconnect, which reports everyone as gone. A
  participant no state names after 1.5 s triggers a refresh of the room. A snapshot of a
  room (a join reply, a refresh) replaces its list instead of merging, then replays the
  events that landed while it was on its way, and a left is matched by session, so one
  that arrives after a rejoin does nothing. A space whose rooms first arrive after `READY`
  is refreshed room by room, and rooms the client can no longer see are forgotten (a call in
  one of them ends).

## End-to-end encryption

Calls are end-to-end encrypted, always, with no plaintext fallback. Each media frame is
encrypted on the sending device and decrypted on the receiving ones, so the SFU forwards
ciphertext it cannot read - and neither can the API, the instance operator, or anyone who
captures the traffic.

**Per-sender keys.** Every participant generates their own 32-byte media key and hands it
to the others (`lib/e2ee/callKeys.ts`). Nobody has to agree on one shared secret, so
there is no key-owner election and no race when two people join at once: each person owns
exactly one key and is the only one who rotates it. LiveKit's key provider is built for
this - keys are set per participant identity, with a 16-slot key ring so a rotation and
the key it replaces are both briefly live and nobody's audio cuts out.

**Distribution rides the existing Olm channel.** A key is Olm-encrypted separately to each
recipient *device* and sent over the same to-device channel Megolm room keys already use.
The server relays ciphertext. That means call keys inherit the text E2EE's properties:
real per-device sessions, and safety numbers as the out-of-band backstop against a server
substituting device keys. The sender of an incoming key is taken from the Olm decryption,
never from the payload, and a key claiming a LiveKit identity its sender doesn't own is
dropped. The announcement names the call's room by its federated identity
(`!origin:domain`, the same on every instance) alongside the sender's local id: a PM or a
mirrored channel has a different local id on each instance, and a receiver only installs
a key for the call it is in, so a key filed under someone else's local id would sit
unused and the peer's media would never decrypt.

**Rotation on membership change.** Joining or leaving makes everyone roll their key onto
the next ring slot and redistribute (debounced, so a burst of joins costs one rotation;
serialised, so a change that lands mid-rotation queues rather than races). Someone who
leaves cannot decrypt what follows; someone who joins cannot decrypt what the SFU already
carried. Same policy Megolm text rooms use.

**Order matters.** A key is always handed out *before* a frame uses it: on join, our key
goes to everyone present before the microphone is published, and a rotation sends the
new slot's key first and switches the encoder only once the to-device messages are away.
Switching first would drop our audio at every peer for as long as delivery takes - and
their decoder, having lost the keyframe, would show nothing until the next one. When a
peer's key does arrive late (we joined after their camera was on), the frames before it
were dropped, so the store re-attaches that peer's video once the key is installed; under
adaptive stream that pauses and resumes the subscription and the server answers with a
keyframe at once, instead of waiting for the browser's own request seconds later.

**No silent downgrade.** A browser without insertable streams / encoded transforms is
refused the join with an explanation rather than connecting in the clear, and if enabling
encryption or installing the local key fails the client hangs up instead of continuing.
The stage shows a lock while encrypted, and names anyone whose key hasn't arrived yet.

**Bots in calls.** A bot can join a space voice room, on its own instance or in a space
hosted on another (a music bot, say; never a PM call, `403 bot_voice_room`), and is keyed
exactly like a person: it registers an Olm device, sends its own media key, installs the
others', and rotates on membership change. strafe.js does this in
`@strafechat/strafe.js/voice`. Two rules keep that device from becoming a way into text:
the API lets a device exchange keys with a bot's only while the two share a voice room
(`relationshipChecker.CanExchangeKeys` in equinox; for a mirrored room it asks the origin who
is there before refusing, since its own copy can lag a joiner's keys), and clients never include a bot when
they share a room's Megolm keys. Clients mark bots in the call with their bot tag.

What this does *not* cover: the server still decides who is in a room, so it could add a
participant your client would then encrypt to - the same trust boundary the text E2EE has,
and the same answer (verify safety numbers). Codec headers stay in the clear because the
SFU needs them to route, so frame sizes and timing are visible; the picture and audio are
not. Verified by pointing a client with valid credentials but no key at a call: it
receives every packet and decodes none of them, rendering noise instead of the picture.

## Calls across instances

A PM, group or space voice room shared with another instance is hosted by the room's
**origin** instance: its LiveKit carries the media, it mints every token, and it owns the
voice states and the call object. The other instances mirror those over federation (see
`FEDERATION.md`, "Calls across instances", for the wire), so everything above - states,
events, ringing, `call_started` / `call_ended` system messages - looks the same there. Two
details differ: participants in such rooms are named `<federated id>.<session>` towards
LiveKit (the `identity` field on a voice state carries it, and the client maps it back
through its federated-id registry), and the join result's `url` is the origin's LiveKit,
which the user's browser must be able to reach. On a mirror a state's `space_id` and
`moved_to` are the mirror's own ids, and `token_issued_at` means "last heard from the
origin".

The origin's reconciler and webhooks are the only ones that matter for these rooms; a
mirror never reconciles them against its own LiveKit. Its sweep asks the origin instead
(`POST /rooms/voice/states`, every 30 s, for the rooms it holds states or a call for),
because a relay gets one attempt and a lost left would leave a ghost that clients go on
encrypting to. The answer only ever changes the mirror's copy (`applyOriginAnswer` in
`voice/mirror.go`): it never calls `leave()`, which would ask the origin to remove users it
may be hosting itself. A relayed state for someone held in another mirrored room clears
that copy, unless they are this instance's own user, whose join went through here, or the
other copy is the newer. How long a wrong state can last:

| Situation | Longest a stale state lasts |
| --- | --- |
| The origin answers | One sweep or two, under a minute |
| The origin stops answering | About five minutes, asked once a minute meanwhile. A blip must not hang up a live call, but past that the mirror publishes left for that origin's rooms, which hangs up its clients even if the origin's LiveKit is still up. The first answer afterwards restores whoever is still there |
| The origin predates the states endpoint | No limit: its whole-request `404` is remembered for an hour and states stay as they were written, ghosts included. Such an origin relays nothing for space rooms either |
| The mirror predates the endpoint | No limit for a lost left: it never asks. A current origin's relays still clear whoever leaves |

Moderation forwards before anything is read locally, since a mirror's copy may be stale and
only the origin's LiveKit can act: the checks and the audit entry are the origin's, and the
relay that follows updates the mirror. In a space, relays and the pull are scoped to who may
know: a peer with no member who can view the room hears only about its own users (not even
a left for anyone else), and the pull tells it the same, which clears anything else it holds
within about a minute of losing its last viewer. Which of this needs both sides upgraded is in
`FEDERATION.md`, "Mixed versions".

## Not done

- Soundboards, and "Go Live" stream discovery.
- Cross-signing, so a new device of someone you already verified is trusted automatically;
  today each device is verified on its own (this is inherited from the text E2EE).
