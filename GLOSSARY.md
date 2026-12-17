# AniList-Arr Sync

Synchronizes a user's AniList watch list with Sonarr and Radarr, resolving anime titles to TVDB/TMDB entries and applying configured monitoring and cleanup policies.

## Language

**Activity History**:
A durable, item-level audit log of completed media mutations, **Review Queue** triage, **Blocklist** changes, rejected **Staged Action**s, and **Mapping Override** edits.
_Avoid_: Sync History, Event Log

**System Events**:
A capped operational diagnostic log of application lifecycle messages, **Sync Run** summaries, warnings, and errors, separate from **Activity History**.
_Avoid_: Activity Log

**Sync Run**:
A single execution of the synchronization pipeline against AniList, Sonarr, and Radarr, triggered on a schedule, manually from the web UI, or via CLI.
_Avoid_: Sync Job, Sync History

**Staged Action**:
A deferred media mutation queued during a dry-run **Sync Run** that awaits user approval or rejection before touching Sonarr or Radarr.
_Avoid_: Dry-Run Action, Pending Sync

**Review Queue**:
Pending anime items that could not be automatically resolved or require episode selection before synchronization can proceed.

**Blocklist**:
The set of ignored AniList titles excluded from synchronization.
_Avoid_: Ignore List

**Mapping Override**:
A user-defined mapping from an AniList title to a specific TVDB or TMDB target, season, or episode range.

**Country Profile Override**:
A user-defined rule mapping an AniList country of origin to a specific Sonarr or Radarr quality profile, applied when adding new entries.
_Avoid_: Country Override, Quality Profile Override
