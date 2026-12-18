# Asset API Account-artifact governance scope

Automated Account-artifact scope is only the account.avatar namespace and the rows mechanically linked through their asset_id values. DSR upload intake is retired and the verified-empty legacy artifact namespaces are outside the active inventory and cleanup scope. The artifact subject is assets.owner_id; grant subject_id is a reader and is not the artifact owner. Grant expiry or revocation denies access but does not delete a Blob or a grant row.

The automated inventory covers Account asset metadata, upload sessions, grants, scan and derivative state, poison-event metadata, and the staged purge lifecycle. FK-linked scan, derivative, and outbox rows cascade when parent asset metadata is hard-deleted. Poison rows retain textual asset_id lookup only: they have no parent FK, so no cascade is claimed. Their attribution and retention remain manual and pending_legal.

## Member passport photos

The dedicated Blob dataset holds encrypted normalized photos, wrapped data
keys and a digest of each member subject and version. Account resolves the
subject, including dependent profiles, and controls authorization, version
retirement and retries. Its signed deletion command replaces the exact object
with a zero-byte marker. This prevents delayed creation after retirement.
The digest remains sensitive. Storage recovery settings can retain previous
ciphertext. There is no independent Asset TTL or approved legal retention
period. No passport image enters the avatar cleanup or ordinary grant flow.

## Adjacent shared/manual scope

asset_collections, asset_collection_items, asset_collection_acl, asset_collection_mutations, asset_content_tickets, and asset_collection_acl_audit are adjacent shared/manual scope. ACL subject_id identifies a reader; ticket user_id identifies a ticket user; mutation payloads are shared operation records; and audit actor_user_id identifies an operator. None makes every collection or media row an Account-owned artifact, so collection lifecycle and collection retention remain separate from the Account-artifact purge lifecycle.

Collection retention runs daily at 19:00 UTC (03:00 Asia/Taipei): `retentionScheduleEnabled=true` and `retentionApplyEnabled=true`. The worker still selects only active `line.group.media-sync` assets created by `hhc-line-function-bot` that are not deleted, are not retention-exempt, and have expired under their collection policy. Enabling the schedule makes accumulated expired items eligible at the next run; review a fresh read-only preflight before the activation release.

Checksums, hashes, and public visibility do not anonymize an artifact or remove its Account-artifact classification.

schema_migrations.version, schema_migrations.checksum, and schema_migrations.applied_at are excluded operational metadata.


## Broadcast policy metadata

B1 capture/package epochs, recording_broadcast_ranges, and the R2 broadcast.json authority mirror are CMS-owned security and activity metadata. Raw media cleanup does not remove these fences, revoke their history, or imply a legal retention period. They contain no viewer credentials or viewer identity. Their retention remains manual and pending_legal, independently of Account-artifact purging and disposable HLS bytes.

## Dedicated LINE source controls

The new collection `acl_revision`, `source_policy_version`, and `binding_generation` fields are security fences. Item `publication_state` controls visibility; `publication_operation` is an opaque idempotency lookup, never a LINE message identifier. These remain in the adjacent shared/manual collection scope above. Staged items are excluded from reader metadata and cursors. Source bytes expire at their immutable 90-day publication deadline, independently of collection retention; `Store.ExpireLineSource` includes unattached originals. No existing retention schedule or worker admission is changed by this contract.
