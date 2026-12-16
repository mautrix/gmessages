# v26.12

* Added better error messages for various disconnections and message send errors.
* Added bridging for link previews from Google Messages.
* Added support for leaving, kicking and inviting users from Matrix in RCS
  groups.
* Added support for importing sticker packs to Matrix.
* Added support for direct media.
* Added mark unread bridging.
* Changed login IDs again to hopefully be stable even when switching Google
  Messages back and forth between two devices.
* Fixed unnecessary portals being created from placeholder conversations.

# v26.11

* Added support for bridging location messages to Matrix.
* Added read receipt sync when resyncing chat list.
* Added more descriptive error when a send fails and the phone has no SIM card.
* Added support for renaming RCS groups from Matrix.
* Changed relogin to fail if the previously paired phone ID no longer exists.
  * When this happens, make a new login and log out the old one manually instead
    of using the relogin command.
* Reduced long polling stream read buffer to save some memory.
* Changed message handling to prevent replacing already bridged media with an
  unavailable media placeholder.
* Fixed Google account pairing failing when the ephemeral public key is shorter
  than expected.
* Fixed reading chat/user IDs from messages when the phone sends them in a new
  format.

# v26.10

* Added support for re-pairing with existing cookies by just tapping the emoji
  on your phone.
* Added support for blocking and unblocking users.
* Changed Google logins to use a potentially more stable ID, so that relogins
  wouldn't have to delete all bridged rooms.
* Changed room capabilities to reject captions in RCS chats.
* Changed message bridging to drop reply metadata if the target was sent over
  SMS even though the chat is currently RCS.
* Fixed pending events not being acked on logout, which leads to old events
  being replayed if the same cookies are used to relogin.

# v26.09

* Bumped minimum Go version to 1.26.
* Added deduplication to reuse rooms when the internal conversation ID of a
  direct chat changes.
* Added more automatic resyncing if the connection appears stalled.
* Added handling for the push throttle state that the mobile app goes into in
  some cases.
* Added retrying for acknowledging incoming messages to ensure the connection
  doesn't get stuck due to failed acks.
* Refactored phone pinging.
* Changed media downloads to stream large files via the disk instead of storing
  in memory.
* Changed chat sync to not bridge empty DMs with no other members.
* Fixed lack of error notice if the phone doesn't respond when the bridge is
  restarted.

# v26.08

* Added code to prepare for stable portal identifiers.
  * ~~You must upgrade to this release before upgrading to a newer version.~~
    The migration to stable portal identifiers has been cancelled, as it turned
    out the identifiers were unstable.
* Updated Docker image to Alpine 3.24.
* Made ghost avatars update faster when contact entry is replaced.
* Fixed format of transaction IDs used to send messages.

# v26.05

* Added automatic retry on network errors when refreshing auth token.
* Changed default phone ping interval to 20 minutes, as too low intervals can
  cause battery issues.
* Stopped handling message deletions during mobile SMS database sync, as the
  phone sometimes sends them incorrectly.
* Disabled support for QR login as Google has discontinued it.
* Fixed handling remote echoes of outgoing messages received via backfill.

# v26.04

* Fixed ghost names sometimes being replaced with phone numbers even when
  contact name is available.
* Made phone ping interval configurable and changed the default to 1 minute.

# v26.02

* Bumped minimum Go version to 1.25.
* Added group avatar support in RCS groups.
* Fixed deleting chats where the ghost phone number isn't cached.

# v26.01

* Updated Docker image to Alpine 3.23.
* Added support for certain types of media messages from Google Messages where
  the media is embedded rather than available as a separate download.
* Fixed panic if group creation fails.

# v25.11

* Added better error messages for some login errors.
* Removed MMS media size limits (the phone will compress all sent media).

# v25.10

* Switched to calendar versioning.

# v0.7.0 (2025-09-16)

* Removed legacy provisioning API and database legacy migration.
  Upgrading directly from versions prior to v0.5.0 is not supported.
  * If you've been using the bridge since before v0.5.0 and have prevented the
    bridge from writing to the config, you must either update the config
    manually or allow the bridge to update it for you **before** upgrading to
    this release (i.e. run v0.6.5 once with config writing allowed).
* Added support for typing notifications in both directions.
* Added suport for incoming read receipts in group chats.
* Added support for creating group chats.
* Fixed issue where new group chats would incorrectly remain as read-only in
  some cases.

# v0.6.5 (2025-08-16)

* Deprecated legacy provisioning API. The `/_matrix/provision/v1` endpoints will
  be deleted in the next release.
* Bumped minimum Go version to 1.24.

# v0.6.4 (2025-07-16)

* Added slightly better messages for unknown Google account pairing errors.
* Improved logging for starting DMs.

# v0.6.3 (2025-06-16)

* Updated Docker image to Alpine 3.22.
* Fixed MMS messages sometimes coming from a different ghost user than the ones
  visible in the member list.

# v0.6.2 (2025-05-16)

* Fixed cookie login not working properly by pasting a cURL command.
* Fixed unnecessary edits being bridged when sending media.
* Fixed file names in incoming voice messages.
* Stopped bridging own SIM change messages.

# v0.6.1 (2025-03-16)

* Bumped minimum Go version to 1.23.
* Added support for signaling supported features to clients using the
  `com.beeper.room_features` state event.

# v0.6.0 (2024-12-16)

* Added support for re-authenticating expired Google logins without having to
  re-pair to the phone.
* Stopped bridging theme change messages.
* Updated Docker image to Alpine 3.21.

# v0.5.2 (2024-11-16)

* Fixed room names not being automatically fixed in cases where Google Messages
  reuses an existing chat ID for a different chat.

# v0.5.1 (2024-10-16)

* Fixed some cases of not receiving messages after a brief disconnection.

# v0.5.0 (2024-09-16)

* Bumped minimum Go version to 1.22.
* Rewrote bridge using bridgev2 architecture.
  * It is recommended to check the config file after upgrading. If you have
    prevented the bridge from writing to the config, you should update it
    manually.

# v0.4.3 (2024-07-16)

* Added support for new protocol version in Google account pairing.
* Added support for handling messages being modified, e.g. full-res media
  arriving later than the thumbnail.
  * This may or may not cover actual RCS edits if/when those are rolled out.

# v0.4.2 (2024-06-16)

* Added error message if phone doesn't send echo for outgoing message in
  time.
* Added better error messages for some message send failures.
* Added logging for RPC request and response IDs.
* Fixed sending messages incorrectly forcing RCS in some cases causing failures
  (e.g. when using dual SIM and sending from a SIM with RCS disabled).
* Fixed ping loop getting stuck (and therefore not keeping the connection
  alive) if the first ping never responds.
* Removed unnecessary sleep after Google account pairing.

# v0.4.1 (2024-05-16)

* Added support for sending captions.
  * Note that RCS doesn't support captions yet, so sending captions in RCS
    chats will cause weirdness. Captions should work in MMS chats.
* Fixed frequent disconnections when using Google account pairing with an
  email containing uppercase characters.
* Fixed some cases of spam messages being bridged even after Google's filter
  caught them.

# v0.4.0 (2024-04-16)

* Added automatic detection and workarounds for cases where the app stops
  sending new messages to the bridge.
* Improved participant deduplication and extended it to cover groups too
  instead of only DMs.
* Fixed some cases of Google account pairing not working correctly.
* Fixed database errors related to ghosts after switching phones or clearing
  data on phone (caused by the ghost avatar fix in 0.3.0).

# v0.3.0 (2024-03-16)

* Bumped minimum Go version to 1.21.
* Added support for pairing via Google account.
  * See [docs](https://docs.mau.fi/bridges/go/gmessages/authentication.html)
    for instructions.
  * There are no benefits to using this method, it still requires your phone to
    be online. Google Fi cloud sync is still not supported.
* Added deduplication for DM participants, as Google randomly sends duplicate
  participant entries sometimes.
* Added voice message conversion.
* Changed custom image reactions to be bridged as `:custom:` instead of a UUID.
  Google Messages for Web doesn't support fetching the actual image yet.
* Fixed sending reactions breaking for some users.
* Fixed ghost user avatars not being reset properly when switching phones or
  clearing data on phone.

# v0.2.4 (2024-01-16)

* Fixed panic handling read receipts if the user isn't connected.
* Fixed some error states being persisted and not being cleared properly
  if the user logs out and back in.

# v0.2.3 (2023-12-16)

* Added error notice if user switches to google account pairing.

# v0.2.2 (2023-11-16)

No notable changes.

# v0.2.1 (2023-10-16)

* Added notice messages to management room if phone stops responding.
* Fixed all Matrix event handling getting blocked by read receipts in some cases.
* Fixed panic if editing Matrix message fails.

# v0.2.0 (2023-09-16)

* Added support for double puppeting with arbitrary `as_token`s.
  See [docs](https://docs.mau.fi/bridges/general/double-puppeting.html#appservice-method-new) for more info.
* Switched to "tablet mode", to allow using the bridge in parallel with
  Messages for Web.
  * You can have two tablets and one web session simultaneously. The bridge
    will now take one tablet slot by default, but you can change the device
    type in the bridge config.
  * Existing users will have to log out and re-pair the bridge to switch to
    tablet mode.
* Added bridging for user avatars from phone.
* Fixed sending messages not working for some users with dual SIMs.
* Fixed message send error status codes from phone not being handled as errors.
* Fixed incoming message and conversation data sometimes going into the wrong
  portals.
* Fixed bridge sometimes getting immediately logged out after pairing.
* Fixed some cases of attachments getting stuck in the "Waiting for file" state.
* Fixed reactions not being saved to the database.
* Fixed various panics.
* Fixed race conditions when handling messages moving between chats.
* Fixed Postgres connector not being imported when bridge is compiled without
  encryption.

# v0.1.0 (2023-08-16)

Initial release.
