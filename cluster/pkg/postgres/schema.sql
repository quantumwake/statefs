-- statefs-node-cluster directory schema.
-- The cluster tracks ONLY node membership and namespace -> node pinnings.
-- It never tracks blocks.

-- One migrator at a time. Store.Migrate sends this whole file as a single
-- multi-statement execution, which Postgres runs in one implicit
-- transaction, so this transaction-scoped advisory lock holds until the
-- last statement commits. Two directory replicas starting together (a
-- rolling deploy with surge, or two test packages against one database)
-- otherwise take the ALTER TABLE locks below in different orders and
-- deadlock each other; seen 2026-09-13 when the minted_in_tenant_id
-- constraint swap landed. The second migrator simply waits, then finds
-- every IF NOT EXISTS already satisfied.
SELECT pg_advisory_xact_lock(hashtext('statefs-cluster'), hashtext('migrate'));

CREATE TABLE IF NOT EXISTS statefs_cluster_node (
    node_id        TEXT PRIMARY KEY,
    base_url       TEXT NOT NULL,
    status         TEXT NOT NULL DEFAULT 'ACTIVE',     -- ACTIVE | DRAINING | DOWN
    last_heartbeat TIMESTAMPTZ NOT NULL,
    registered_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    meta_json      JSONB NOT NULL DEFAULT '{}'::jsonb
);

-- The directory: authoritative namespace -> node. Sticky; one owner per namespace.
CREATE TABLE IF NOT EXISTS statefs_cluster_namespace_pin (
    namespace  TEXT PRIMARY KEY,
    node_id    TEXT NOT NULL REFERENCES statefs_cluster_node(node_id),
    pinned_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_pin_node    ON statefs_cluster_namespace_pin(node_id);
-- Namespace identity metadata: the SCOPE a namespace is linked to — a
-- JSON blob of claim-like keys and values (user id, firm, tenant, …).
-- The GIN index serves containment search (scope @> '{"firm":"x"}').
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS scope JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS cordoned BOOLEAN NOT NULL DEFAULT false;
-- One value for each life of a name: a delete drops the row and a new create gets a new value (RFC-0036 §4.2, leftover of the same incarnation).
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS incarnation UUID NOT NULL DEFAULT gen_random_uuid();
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS durability TEXT NOT NULL DEFAULT 'async';
CREATE INDEX IF NOT EXISTS idx_pin_scope ON statefs_cluster_namespace_pin USING gin(scope);
CREATE INDEX IF NOT EXISTS idx_node_status ON statefs_cluster_node(status);

-- RFC-0019 amendment: application-managed namespaces. The confinement key
-- an application-created namespace carries — the seat (a membership id,
-- like owner_membership_id beside it) that CREATED this pin, stamped once
-- and never changed. No REFERENCES clause, exactly like owner_membership_id
-- above: a review of minted_in_tenant_id found that an ON DELETE SET NULL on a confinement
-- column silently UNCONFINES whatever it guards the moment the referenced
-- row moves — here that would mean every namespace an application made
-- quietly loses its creator, and with it the only check that keeps a
-- second application off it, the instant the creating seat's row is
-- touched. A plain column with no FK at all — owner_membership_id's own
-- choice — carries no such risk, so it is this column's choice too.
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS created_by_membership_id TEXT;
-- Partial: the list route (GET /api/v1/tenant/namespaces) always selects
-- WHERE created_by_membership_id = <seat>, never IS NULL, so an
-- operator-created row (NULL, the overwhelming majority in most
-- deployments) costs this index nothing.
CREATE INDEX IF NOT EXISTS idx_pin_created_by ON statefs_cluster_namespace_pin(created_by_membership_id)
    WHERE created_by_membership_id IS NOT NULL;

-- ─── P4: replication groups — instances, terms, promotion ledger ───────────
-- A node_id names a replication GROUP; instances are its members. The
-- directory tracks membership, role, liveness, and replication marks — it
-- never touches data (directory, not proxy).

CREATE TABLE IF NOT EXISTS statefs_cluster_node_instance (
    instance_id    TEXT PRIMARY KEY,
    node_id        TEXT NOT NULL REFERENCES statefs_cluster_node(node_id),
    role           TEXT NOT NULL DEFAULT 'REPLICA',    -- PRIMARY | REPLICA | WITNESS
    status         TEXT NOT NULL DEFAULT 'ACTIVE',     -- ACTIVE | SUSPECT | DEAD
    base_url       TEXT NOT NULL,
    grpc_addr      TEXT NOT NULL DEFAULT '',           -- replication feed endpoint
    last_heartbeat TIMESTAMPTZ NOT NULL,
    registered_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- D4-1: per-namespace {heard,written} marks (capped list) + an aggregate
    -- sort key so promotion can ORDER BY without unpacking JSON.
    written_total  BIGINT NOT NULL DEFAULT 0,
    marks_json     JSONB NOT NULL DEFAULT '{}'::jsonb
);

-- At most ONE live primary per group — the invariant the promotion CAS rides on.
CREATE UNIQUE INDEX IF NOT EXISTS uq_instance_primary
    ON statefs_cluster_node_instance(node_id) WHERE role = 'PRIMARY' AND status <> 'DEAD';
CREATE INDEX IF NOT EXISTS idx_instance_node ON statefs_cluster_node_instance(node_id);

-- Current leadership term lives on the group row (fencing token source).
ALTER TABLE statefs_cluster_node ADD COLUMN IF NOT EXISTS current_term BIGINT NOT NULL DEFAULT 1;

-- D4-12 heartbeat payload: member-monotonic seq (last-writer-wins guard so a
-- delayed report can't regress marks) + member send timestamp (telemetry
-- only — staleness always uses last_heartbeat, stamped on OUR clock).
ALTER TABLE statefs_cluster_node_instance ADD COLUMN IF NOT EXISTS heartbeat_seq BIGINT NOT NULL DEFAULT 0;
ALTER TABLE statefs_cluster_node_instance ADD COLUMN IF NOT EXISTS heartbeat_sent_at TIMESTAMPTZ;

-- Metering (engine -> heartbeat -> directory -> console/billing): the
-- member's last-reported per-namespace footprint (rows + bytes by component).
ALTER TABLE statefs_cluster_node_instance ADD COLUMN IF NOT EXISTS sizes_json JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE statefs_cluster_node_instance ADD COLUMN IF NOT EXISTS sizes_total_json JSONB;
-- Housekeeping as last reported: compaction stats + S3 tier (bucket/prefix).
ALTER TABLE statefs_cluster_node_instance ADD COLUMN IF NOT EXISTS maintenance_json JSONB;
ALTER TABLE statefs_cluster_node_instance ADD COLUMN IF NOT EXISTS namespace_count BIGINT NOT NULL DEFAULT 0;

-- Resource telemetry (RFC-0020): the member's last-reported CPU, memory,
-- disk and IO sample, in the pkg/resources.Resources wire shape. A
-- heartbeat with no block writes NULL, replacing whatever the previous
-- report said (the same rule maintenance_json already follows).
ALTER TABLE statefs_cluster_node_instance ADD COLUMN IF NOT EXISTS resources_json JSONB;

-- In-cluster control endpoint for leader-driven operations (switchover,
-- bootstrap reads). base_url may be an EXTERNAL ingress host.
ALTER TABLE statefs_cluster_node_instance ADD COLUMN IF NOT EXISTS control_url TEXT NOT NULL DEFAULT '';

-- D4-3: promotions are EVENTS — the term ledger records history, including
-- the promotion position per namespace (RFC-0003 §5 fork-point source for a
-- rejoining ex-primary).
CREATE TABLE IF NOT EXISTS statefs_cluster_term_ledger (
    node_id           TEXT NOT NULL REFERENCES statefs_cluster_node(node_id),
    term              BIGINT NOT NULL,
    promoted_instance_id TEXT NOT NULL,
    -- Per-namespace WRITTEN positions of the promoted candidate at the term
    -- bump = the FORK POINT (RFC-0003 §5): shared history ends here; anything
    -- beyond it on a deposed primary's log is the forked suffix to archive.
    fork_positions_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    reason            TEXT NOT NULL DEFAULT '',
    at                TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (node_id, term)
);

-- ─── RFC-0011 v2: identity × membership ───────────────────────────────
-- GREENFIELD (2026-09-05, pre-prod, twice in one day): the v1 tables
-- (user-under-one-tenant, key-attached grants) are dropped, not migrated.
-- The v2 shape: an IDENTITY (person or service — kind is a flag) proves
-- itself with N AUTHENTICATORS, belongs to N tenants through MEMBERSHIPs,
-- and is granted namespaces per membership. Every acting credential is
-- still exactly ONE (identity, tenant).

DROP TABLE IF EXISTS statefs_auth_user;
DROP TABLE IF EXISTS statefs_api_key;
-- statefs_grant keeps its NAME across v1 → v2, so a bare DROP here would
-- wipe every grant on every boot (it did, until 2026-09-07). Drop only
-- the v1 shape — the one that hung off a key (key_hash) — and leave the
-- v2 table (membership_id) alone.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
                WHERE table_schema = current_schema() AND table_name = 'statefs_grant' AND column_name = 'key_hash') THEN
        DROP TABLE statefs_grant;
    END IF;
END $$;
DROP TABLE IF EXISTS statefs_identity_key;
DROP TABLE IF EXISTS statefs_user;
ALTER TABLE statefs_cluster_namespace_pin DROP COLUMN IF EXISTS owner_user_id;

CREATE TABLE IF NOT EXISTS statefs_tenant (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    slug         TEXT NOT NULL UNIQUE,      -- the claim value ({"tenant": slug})
    display_name TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- WHO: one row per person or service identity, global (username is the
-- login/registration handle; tenancy lives in memberships).
CREATE TABLE IF NOT EXISTS statefs_identity (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    username   TEXT NOT NULL UNIQUE,
    kind       TEXT NOT NULL DEFAULT 'person',   -- person | service | agent
    created_by UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- HOW an identity proves itself — plural, labeled per machine, each
-- individually revocable, each tagged with its algorithm (§12.6).
--   password    material = bcrypt hash            (persons; console login)
--   api_key     material = SHA-256(raw) hex       (indexed lookup; raw shown once)
--   public_key  material = base64 raw public key  (alg says how to verify)
--   jwt_claims  material = canonical JSON {"iss":…,"seat":…,"tenant":…[, extra claims]},
--               sorted keys (auth.BindingMaterial): no secret — a verified
--               id_token from an external OIDC issuer whose mapped claims
--               satisfy it proves this identity. Validate-only; the
--               directory issues nothing.
CREATE TABLE IF NOT EXISTS statefs_authenticator (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    identity_id  UUID NOT NULL REFERENCES statefs_identity(id) ON DELETE CASCADE,
    kind         TEXT NOT NULL,                    -- password | api_key | public_key | jwt_claims
    alg          TEXT NOT NULL DEFAULT '',         -- '' | ed25519 | (ml-dsa-44 …)
    material     TEXT NOT NULL,
    key_prefix   TEXT NOT NULL DEFAULT '',         -- api keys: display handle (sk_ab12…)
    label        TEXT NOT NULL DEFAULT '',
    created_by   UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at   TIMESTAMPTZ,
    last_used_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_authenticator_identity ON statefs_authenticator(identity_id);
-- Capabilities a credential may exercise (a comma list of read | write |
-- manage). They only NARROW: a key never exceeds its seat + grants.
-- Passwords are always full; existing rows backfill to full so nothing
-- issued before this column changes behavior.
ALTER TABLE statefs_authenticator ADD COLUMN IF NOT EXISTS caps TEXT NOT NULL DEFAULT 'read,write,own';
-- 2026-09-07 (PERMISSIONS.md §5): the own capability — lifecycle + grants on
-- what is mine. Passwords and enrolled keys made BEFORE that day gain it;
-- api keys keep the caps they were minted with. The date bound keeps this a
-- one-time backfill: the script runs again on each schema change, and an
-- enrolled key minted later with narrower caps (an enrollment token with
-- caps ["read"]) must keep them.
UPDATE statefs_authenticator SET caps = caps || ',own'
 WHERE kind IN ('password', 'public_key') AND caps NOT LIKE '%own%'
   AND created_at < TIMESTAMPTZ '2026-09-08 00:00:00+00';
-- api-key lookup is by hash; one password per identity.
CREATE UNIQUE INDEX IF NOT EXISTS uq_authenticator_material ON statefs_authenticator(kind, material) WHERE kind <> 'password';
CREATE UNIQUE INDEX IF NOT EXISTS uq_authenticator_password ON statefs_authenticator(identity_id) WHERE kind = 'password';

-- 2026-11-28: jwt_claims (validate-only OIDC). statefs_authenticator.kind and
-- statefs_token_issue.kind are unconstrained TEXT, so the new kind needs no
-- column change; uq_authenticator_material above (kind, material, every kind
-- but password) is the guarantee the just-in-time seat relies on — two racing
-- first logins cannot both bind the same claims — and it also serves the
-- binding lookup (kind = 'jwt_claims' AND material = ANY(candidates)).
-- disabled_at: a removed jwt_claims binding is kept and stamped, never
-- deleted, so the next valid id_token re-activates the SAME identity
-- (postgres/jwtclaims.go). NULL on every other kind.
ALTER TABLE statefs_authenticator ADD COLUMN IF NOT EXISTS disabled_at TIMESTAMPTZ;

-- WHOSE: the identity's seat in a tenant. Any kind may hold an admin seat
-- (2026-09-07). Ownership and grants hang off THIS row.
CREATE TABLE IF NOT EXISTS statefs_membership (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    identity_id UUID NOT NULL REFERENCES statefs_identity(id) ON DELETE CASCADE,
    tenant_id   UUID NOT NULL REFERENCES statefs_tenant(id) ON DELETE CASCADE,
    is_admin    BOOLEAN NOT NULL DEFAULT false,
    created_by  UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (identity_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_membership_tenant ON statefs_membership(tenant_id);

-- Grants widen a MEMBERSHIP beyond its owned namespaces (write implies
-- read). Rotating a key never touches these; removing the membership
-- cascades them away. incarnation is the pin's life. A later pin of
-- the same name has another value, so a row left behind gives nothing.
CREATE TABLE IF NOT EXISTS statefs_grant (
    membership_id UUID NOT NULL REFERENCES statefs_membership(id) ON DELETE CASCADE,
    namespace     TEXT NOT NULL,
    access        TEXT NOT NULL DEFAULT 'read',  -- read | write | none
    created_by    UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    incarnation   UUID NOT NULL,
    PRIMARY KEY (membership_id, namespace)
);

-- Who holds a grant on one namespace: the namespace access view (who
-- reaches this namespace) and a namespace's grant list. The primary key
-- leads with membership_id, so without this index each such read scans
-- the whole table, all tenants. The table is small: a plain CREATE INDEX
-- holds its lock for well under a second.
CREATE INDEX IF NOT EXISTS idx_grant_namespace ON statefs_grant(namespace);

-- Fleet bootstrap: a single-use, short-lived token an admin mints so a
-- service can register its OWN locally generated public key (§12.3).
CREATE TABLE IF NOT EXISTS statefs_enrollment_token (
    token_hash  TEXT PRIMARY KEY,
    identity_id UUID NOT NULL REFERENCES statefs_identity(id) ON DELETE CASCADE,
    created_by  UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL,
    used_at     TIMESTAMPTZ
);
-- Capabilities the minting admin bound to the token (RFC-0011 §12.3):
-- the enrolled key gets these, and the host may only narrow them.
ALTER TABLE statefs_enrollment_token ADD COLUMN IF NOT EXISTS caps TEXT NOT NULL DEFAULT 'read,write,own';
-- A PASSPHRASE on the token (2026-09-07, added with invitations): an
-- optional second secret that never travels in the URL, so a URL scraped
-- out of a chat or a transcript is not on its own a credential. Stored as
-- an argon2id PHC string (it is a human secret, not a 256-bit token);
-- '' = unprotected, which is still allowed and still the same flow.
-- failed_attempts counts WRONG passphrases only; the fifth destroys the
-- token, so an online guesser never gets a sixth.
ALTER TABLE statefs_enrollment_token ADD COLUMN IF NOT EXISTS passphrase_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE statefs_enrollment_token ADD COLUMN IF NOT EXISTS failed_attempts INTEGER NOT NULL DEFAULT 0;

-- INVITATIONS (2026-09-07, RFC-0011 amendment §12.5): an enrollment token bound
-- to a POLICY instead of a member. Redeeming one CREATES the identity, its
-- seat, and its key in a single transaction — the shape ephemeral agent
-- sessions need, where no admin can name a username in advance. The
-- member-bound `en_` token above is untouched.
CREATE TABLE IF NOT EXISTS statefs_invitation (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id      UUID NOT NULL REFERENCES statefs_tenant(id) ON DELETE CASCADE,
    token_hash     TEXT NOT NULL UNIQUE,              -- SHA-256(raw); the raw token is shown once
    kind           TEXT NOT NULL DEFAULT 'agent',     -- service | agent (never person: people sign in)
    caps           TEXT NOT NULL DEFAULT 'read,write,own',  -- the CEILING for every key it creates
    name_prefix    TEXT NOT NULL DEFAULT '',          -- usernames are <prefix>-<key fingerprint>
    uses_left      INTEGER NOT NULL DEFAULT 1,        -- -1 = unlimited until expiry
    uses_total     INTEGER NOT NULL DEFAULT 1,        -- -1 = unlimited (display only)
    ephemeral_secs INTEGER NOT NULL DEFAULT 0,        -- 0 = durable; else the idle window
    sponsor_id     UUID REFERENCES statefs_membership(id) ON DELETE SET NULL,
    sponsor_access TEXT NOT NULL DEFAULT 'own',       -- read | own (§2 of the handoff)
    labels         JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_by     UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at     TIMESTAMPTZ NOT NULL,
    revoked_at     TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_invitation_tenant ON statefs_invitation(tenant_id);
-- The same optional passphrase (§1a). It matters most here: a reusable
-- invitation sits in a host config for weeks, so with a passphrase the
-- config holds the URL and the keychain holds the phrase — a leaked config
-- is then not a leaked tenant. Five wrong passphrases REVOKE the
-- invitation rather than burning one use.
ALTER TABLE statefs_invitation ADD COLUMN IF NOT EXISTS passphrase_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE statefs_invitation ADD COLUMN IF NOT EXISTS failed_attempts INTEGER NOT NULL DEFAULT 0;

-- Sponsorship: the seat that stands behind an invited identity. One level
-- deep by construction (an invited agent can never mint invitations —
-- that needs an admin seat with `manage`). retired_at keeps the seat as a
-- name for ownership, grants and audit after the identity is swept.
ALTER TABLE statefs_membership ADD COLUMN IF NOT EXISTS sponsor_id UUID REFERENCES statefs_membership(id) ON DELETE SET NULL;
ALTER TABLE statefs_membership ADD COLUMN IF NOT EXISTS retired_at TIMESTAMPTZ;
-- The invitation's own sponsor columns were only ever declared inside the
-- CREATE TABLE above, so a database whose statefs_invitation predates them
-- (the kind rig, 2026-09-13: minting answered "column sponsor_id does not
-- exist") never received them. Idempotent on a database that has them.
ALTER TABLE statefs_invitation ADD COLUMN IF NOT EXISTS sponsor_id UUID REFERENCES statefs_membership(id) ON DELETE SET NULL;
ALTER TABLE statefs_invitation ADD COLUMN IF NOT EXISTS sponsor_access TEXT NOT NULL DEFAULT 'own';
CREATE INDEX IF NOT EXISTS idx_membership_sponsor ON statefs_membership(sponsor_id);

-- Provenance and retirement on the invited identity: which invitation made
-- it, its free-form labels, and (ephemeral invitations only) the idle
-- window plus the instant it lapses. The sweeper deletes the
-- authenticators of a lapsed identity; the rows themselves stay.
ALTER TABLE statefs_identity ADD COLUMN IF NOT EXISTS invited_by UUID REFERENCES statefs_invitation(id) ON DELETE SET NULL;
ALTER TABLE statefs_identity ADD COLUMN IF NOT EXISTS labels JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE statefs_identity ADD COLUMN IF NOT EXISTS idle_secs INTEGER NOT NULL DEFAULT 0;
ALTER TABLE statefs_identity ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_identity_expiry ON statefs_identity(expires_at) WHERE expires_at IS NOT NULL;

-- Sessions (RFC-0012 §4): every acting token the exchange mints leaves a
-- row — what was issued, from which credential, until when. Acting
-- tokens stay stateless JWTs; this is the visibility (and later the
-- revocation) record, keyed by the token's jti.
CREATE TABLE IF NOT EXISTS statefs_token_issue (
    jti              TEXT PRIMARY KEY,
    identity_id      UUID NOT NULL REFERENCES statefs_identity(id) ON DELETE CASCADE,
    membership_id    UUID NOT NULL REFERENCES statefs_membership(id) ON DELETE CASCADE,
    authenticator_id UUID REFERENCES statefs_authenticator(id) ON DELETE SET NULL,
    kind             TEXT NOT NULL,                 -- password | api_key | public_key | jwt_claims
    issued_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at       TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_token_issue_membership ON statefs_token_issue(membership_id, expires_at);
-- The other FK columns were unindexed (DB-1): a
-- tenant delete or an identity retire cascaded through this table by
-- sequential scan — 27 s for 200 seats at 2M rows. expires_at alone
-- serves the sweep below.
CREATE INDEX IF NOT EXISTS idx_token_issue_identity      ON statefs_token_issue(identity_id);
CREATE INDEX IF NOT EXISTS idx_token_issue_authenticator ON statefs_token_issue(authenticator_id);
CREATE INDEX IF NOT EXISTS idx_token_issue_expires       ON statefs_token_issue(expires_at);

-- The vault (RFC-0011 + user direction): service-managed key material,
-- SEALED (AES-GCM under the service KEK) before it reaches this table —
-- the database never holds plaintext keys. Swapping in a real KMS
-- replaces the vault implementation, not this schema's callers.
CREATE TABLE IF NOT EXISTS statefs_vault_key (
    name       TEXT PRIMARY KEY,
    sealed     BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Namespace ownership + names (RFC-0011 v2): tenant always; owner is a
-- MEMBERSHIP (per-tenant by construction; NULL = tenant-wide); a
-- searchable display name unique within the tenant (the UUID stays the
-- handle). Tags ride the scope blob ({"tags": [...]}, GIN containment).
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS tenant_id UUID;
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS owner_membership_id UUID;
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX IF NOT EXISTS uq_pin_tenant_display_name
    ON statefs_cluster_namespace_pin(tenant_id, display_name) WHERE display_name <> '';
-- Tenant-scoped reads (the tenant's namespace list, its per-owner counts,
-- a tenant move's FOR UPDATE sweep, an owner's namespace count) filtered
-- on tenant_id or owner_membership_id alone; the partial unique index
-- above needs display_name and skips unnamed rows, so they scanned the
-- whole pin table (PERF-8). pinned_at DESC is the
-- tenant list's order.
CREATE INDEX IF NOT EXISTS idx_pin_tenant ON statefs_cluster_namespace_pin(tenant_id, pinned_at DESC);
CREATE INDEX IF NOT EXISTS idx_pin_owner  ON statefs_cluster_namespace_pin(owner_membership_id);

-- SR-46: a tenant can't be deleted while it
-- holds namespaces. DeleteTenant checks first and names them; this key is
-- the database's half, so a namespace pinned between that check and the
-- delete still refuses it (NO ACTION, never CASCADE: a tenant delete
-- must not drop a pin and leave its WAL and blocks on the members).
-- NOT VALID: rows already orphaned by an earlier delete are left alone
-- (validating would fail the migration on them); every insert, update
-- and tenant delete from now on is checked. The regclass match keeps
-- the existence check to this schema's table (pg_constraint spans them).
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_cluster_namespace_pin_tenant_id_fkey'
           AND conrelid = 'statefs_cluster_namespace_pin'::regclass
    ) THEN
        ALTER TABLE statefs_cluster_namespace_pin
            ADD CONSTRAINT statefs_cluster_namespace_pin_tenant_id_fkey
                FOREIGN KEY (tenant_id) REFERENCES statefs_tenant(id) ON DELETE NO ACTION NOT VALID;
    END IF;
END $$;

-- Index declarations (P15 §1 / RFC-0018 §3): what a namespace declares,
-- beside scope/cordon/durability — an array of {name,type,column,...}
-- (pkg/index.Definition's wire shape). NULL = nothing declared yet,
-- distinct from '[]' (declared, then dropped to nothing via PATCH
-- .../indexes with an empty list).
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS indexes_json JSONB;

-- Allowed kinds (RFC-0035): which row kinds an account may write.
-- On the pin: {"everyone": [...], "by_grant": [...]}. NULL = no rules, so
-- all rows are accepted. The rules go away with the pin, and stay while a
-- namespace is in the trash. On the grant: the by_grant kinds that this
-- seat also gets. No settings_version bump: a member reads the kinds in
-- the ticket, never from the directory.
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS allowed_kinds JSONB;
ALTER TABLE statefs_grant ADD COLUMN IF NOT EXISTS kinds JSONB NOT NULL DEFAULT '[]'::jsonb;

-- Per-member index STATE, folded in from the heartbeat like sizes_json:
-- {"<namespace>": {"<index name>": {"state","built_through","epoch"}}}.
-- The directory aggregates this across a group's live members into the
-- namespace record's index_state (ready only when every live member
-- agrees, at the current epoch).
ALTER TABLE statefs_cluster_node_instance ADD COLUMN IF NOT EXISTS indexes_json JSONB NOT NULL DEFAULT '{}'::jsonb;

-- Per-group settings version (RFC-0018 §10): bumped by every cordon,
-- durability, or index-declaration write to any namespace pinned to the
-- group, under the group row's lock, in the same statement as the pin
-- write (I-2). Carried in every heartbeat ack so a member can tell a
-- missed push apart from a converged one and pull the group's settings
-- on a mismatch (GET .../groups/{id}/settings).
ALTER TABLE statefs_cluster_node ADD COLUMN IF NOT EXISTS settings_version BIGINT NOT NULL DEFAULT 0;

-- ─── RFC-0019: applications and application keys ───────────────────────
-- An APPLICATION is an identity of kind 'application', seated in this
-- reserved tenant (D-A1). Its keys are ordinary public_key
-- authenticators; its scopes are capabilities on the _cluster seat
-- (§6.2). Never listed as a tenant, never routed, never deletable (I-6).
INSERT INTO statefs_tenant (slug, display_name) VALUES ('_cluster', 'cluster') ON CONFLICT (slug) DO NOTHING;

-- Provenance (D-A3): the seat that created a tenant, so an application's
-- reach can be confined to what it made. NULL = the operator created it
-- (unchanged behavior). ON DELETE SET NULL: removing the creating seat
-- must not cascade into the tenants it made.
ALTER TABLE statefs_tenant ADD COLUMN IF NOT EXISTS created_by_membership_id UUID REFERENCES statefs_membership(id) ON DELETE SET NULL;

-- Replay memory for the signed-assertion exchange (D-A4): an assertion is
-- accepted at most once per (sub, nonce) within the skew window, for
-- every kind of subject, not only applications. The primary key IS the
-- uniqueness check (INSERT ... ON CONFLICT DO NOTHING); the index serves
-- the sweeper that deletes rows once their window has passed.
CREATE TABLE IF NOT EXISTS statefs_assertion_nonce (
    sub        TEXT NOT NULL,
    nonce      TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (sub, nonce)
);
CREATE INDEX IF NOT EXISTS idx_assertion_nonce_expiry ON statefs_assertion_nonce(expires_at);

-- ─── RFC-0019 release review (2026-09-13): F2, F6, cleanup ─────────────
-- F2: a credential exchanges into _cluster only if it was minted THROUGH
-- ?tenant=_cluster (identity.go's handleToken). The tenant the mint
-- happened in — NULL for a legacy pre-column row, the minting actor's own
-- tenant otherwise (identity.go's mintedInTenant).
ALTER TABLE statefs_authenticator ADD COLUMN IF NOT EXISTS minted_in_tenant_id UUID REFERENCES statefs_tenant(id) ON DELETE SET NULL;
ALTER TABLE statefs_enrollment_token ADD COLUMN IF NOT EXISTS minted_in_tenant_id UUID REFERENCES statefs_tenant(id) ON DELETE SET NULL;

-- ─── minted_in_tenant_id CASCADEs ─────
-- ON DELETE SET NULL was wrong: an unstamped credential is read as a
-- legacy row, so deleting the tenant a credential was minted in could
-- change where that credential signs in rather than end it. A credential
-- dies with the tenant it was minted in instead.
--
-- Safe on every boot, in all three states: a database that already
-- CASCADEs (confdeltype = 'c') is skipped outright, one that still SET
-- NULLs is converted, and a fresh one is converted the moment the ADD
-- COLUMN above has created the SET NULL constraint. The names are
-- Postgres's own defaults for a column-level reference (<table>_<column>_fkey),
-- which is how the ADD COLUMN above named them and the only way this
-- column is ever created; the DROP is IF EXISTS so a database missing
-- the constraint entirely still ends with exactly one, CASCADE.
-- NOTE: minted_in_tenant_id shipped in this same unreleased series, so no
-- deployment has ever held a SET NULL row to convert.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_authenticator_minted_in_tenant_id_fkey' AND confdeltype = 'c'
    ) THEN
        ALTER TABLE statefs_authenticator DROP CONSTRAINT IF EXISTS statefs_authenticator_minted_in_tenant_id_fkey,
            ADD CONSTRAINT statefs_authenticator_minted_in_tenant_id_fkey
                FOREIGN KEY (minted_in_tenant_id) REFERENCES statefs_tenant(id) ON DELETE CASCADE;
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_enrollment_token_minted_in_tenant_id_fkey' AND confdeltype = 'c'
    ) THEN
        ALTER TABLE statefs_enrollment_token DROP CONSTRAINT IF EXISTS statefs_enrollment_token_minted_in_tenant_id_fkey,
            ADD CONSTRAINT statefs_enrollment_token_minted_in_tenant_id_fkey
                FOREIGN KEY (minted_in_tenant_id) REFERENCES statefs_tenant(id) ON DELETE CASCADE;
    END IF;
END $$;

-- A credential signs in to the tenant where it was made, and nowhere else
-- (2026-12-20, credentialhome.go). So a password carries
-- minted_in_tenant_id too: the tenant where it was set. password_stamp is
-- the SHA-256 of the stored password hash that the tenant belongs to. A
-- build that predates this column replaces a password in place and leaves
-- the tenant behind; then the two do not match and the tenant is not used.
-- '' on every other kind, and on a password that such a build wrote.
-- Additive: a constant default rewrites no row, and no row is backfilled.
-- An older build ignores the column.
ALTER TABLE statefs_authenticator ADD COLUMN IF NOT EXISTS password_stamp TEXT NOT NULL DEFAULT '';

-- Cleanup the review asked for: the provenance column (D-A3, F7) is read
-- on every application-confinement check (confinedTenant, TenantsCreatedBy)
-- but had no index of its own.
CREATE INDEX IF NOT EXISTS idx_tenant_created_by ON statefs_tenant(created_by_membership_id);

-- ─── RFC-0019 §14 review (2026-09-13): R3 backfill ─────────────────────
-- Before minted_in_tenant_id existed, an application's authenticators and
-- enrollment tokens carry NULL there. Applications are seated ONLY in
-- _cluster by construction (§6.2, D-A1), so for them alone the stamp is
-- unambiguous: backfill it to _cluster. A PERSON's key minted before this
-- column existed is left untouched — NULL there is genuinely ambiguous
-- (it could have been minted through any tenant) and needs a re-mint, not
-- a guess. Idempotent: the WHERE guards on the column still being NULL.
UPDATE statefs_authenticator a SET minted_in_tenant_id = (SELECT id FROM statefs_tenant WHERE slug = '_cluster')
  FROM statefs_identity i
 WHERE a.identity_id = i.id AND i.kind = 'application' AND a.minted_in_tenant_id IS NULL;
UPDATE statefs_enrollment_token e SET minted_in_tenant_id = (SELECT id FROM statefs_tenant WHERE slug = '_cluster')
  FROM statefs_identity i
 WHERE e.identity_id = i.id AND i.kind = 'application' AND e.minted_in_tenant_id IS NULL;

-- ─── RFC-0019 §15.5 (D-A9, amended 2026-09-13): the member CORS settings
-- epoch ───────────────────────────────────────────────────────────────
-- A single row (id='singleton') holding the cluster-wide epoch that
-- bumps every time ANY application's origin list changes, or an
-- application is revoked or purged. Persisted, not recomputed from
-- config at boot: the settings_version a member compares against
-- (group_version + epoch) must never go BACKWARD, and the source of
-- change is now per-application mutations at any time, not a single
-- config value compared once at startup — Store.BumpSettingsEpoch is
-- this table's one writer, called by SetApplicationCORSOrigins and by
-- the retire/purge paths when the affected identity is an application
-- with a non-empty origin list.
--
-- The origin allowlist itself is NOT stored here (see
-- statefs_identity.cors_origins below) — one source of truth per the
-- amendment: each application owns its own list, the operator's own
-- CLUSTER_CORS_ORIGINS is config, and the directory computes the union
-- (and the per-tenant map) fresh on every settings pull and heartbeat
-- ack rather than caching a second copy here.
CREATE TABLE IF NOT EXISTS statefs_cluster_settings (
    id    TEXT PRIMARY KEY DEFAULT 'singleton',
    epoch BIGINT NOT NULL DEFAULT 0
);

-- RFC-0019 §15.5 (D-A9, amended): an application's OWN CORS origin
-- allowlist — a registered application manages its own list of browser
-- origins (amendment of 2026-09-13). A comma list (mirrors
-- statefs_authenticator.caps' own convention), validated at the API
-- layer (https-only except localhost, no wildcards, at most 8, no
-- path) before it ever reaches this column; meaningful only for kind
-- 'application' (every other kind's row stays '').
ALTER TABLE statefs_identity ADD COLUMN IF NOT EXISTS cors_origins TEXT NOT NULL DEFAULT '';

-- ─── delta 14 / RFC-0018 §11 (2026-09-14): last append on find ─────────────
-- The activity signal MarksCap cannot provide (node/loops.go's capped
-- detail list only ever shows the largest namespaces by footprint — a
-- small, busy one never appears there). head is this namespace's
-- highest REPORTED head across every heartbeat RecordAppends has ever
-- applied (never the append path itself — see RecordAppends);
-- last_append_at is the heartbeat's own receive time the directory
-- learned of that rise, not the append's own wall-clock instant.
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS head BIGINT DEFAULT 0;
-- review round two (2026-09-14): head is NULLABLE, and NULL means "this
-- pin's head is UNKNOWN — adopt the next report without reading it as
-- activity". Only Repin writes it: a namespace moved to another group
-- lands on a member whose own head may be anything, and resetting to 0
-- instead would make that member's first report a rise from zero and
-- stamp an idle namespace "active now" at the moment of the move. A
-- fresh pin still defaults to 0, not NULL, so a brand-new namespace's
-- very first append is stamped as the activity it genuinely is.
ALTER TABLE statefs_cluster_namespace_pin ALTER COLUMN head DROP NOT NULL;
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS last_append_at TIMESTAMPTZ;

-- ─── RFC-0019 amendment §17 (D-A12, 2026-09-14): act_as, a GRANT on the
-- SEAT ─────────────────────────────────────────────────────────────────
-- "The application should be able to do anything on behalf of the user,
-- provided it was granted access" — refined: impersonation is a grant on
-- the application's own _cluster seat, never a power baked into a key. A
-- capability minted onto a key cannot be withdrawn without destroying the
-- key; a column on the seat can be flipped off and read fresh on every
-- exchange (identity.go's handleToken never trusts a claim for this).
-- Default false: seating an application never hands it the power to act
-- on behalf of anyone it creates until an operator turns this on by hand.
ALTER TABLE statefs_membership ADD COLUMN IF NOT EXISTS act_as BOOLEAN NOT NULL DEFAULT false;

-- The ACTING application on a minted token (same amendment): nullable —
-- NULL for every ordinary exchange, populated only when the token was
-- minted by act_as. Answers "who acted, and as whom" straight off a
-- session row (RecordTokenIssue, LiveSessions). ON DELETE SET NULL: a
-- later purge of the application's own seat (F6's two-step revoke) must
-- not delete the audit row of what it once did on someone else's behalf.
ALTER TABLE statefs_token_issue ADD COLUMN IF NOT EXISTS act_membership_id UUID REFERENCES statefs_membership(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS idx_token_issue_act_membership ON statefs_token_issue(act_membership_id);
-- ...and the acting application's NAME beside the pointer, denormalised
-- on purpose. The SET NULL above keeps the audit ROW when a seat is
-- purged, but it empties the one field that said who acted — exactly the
-- question an audit row exists to answer, and exactly when it is most
-- likely to be asked. A name written once and never updated survives the
-- purge; the id stays for joining while the seat lives.
ALTER TABLE statefs_token_issue ADD COLUMN IF NOT EXISTS act_username TEXT;

-- review finding 3 (2026-09-14, RFC-0018 §11.12): idx_pin_tenant_last_append
-- made EVERY stamp a non-HOT update, rewriting all five of the pin's
-- indexes (this table's PK, idx_pin_node, idx_pin_scope's GIN,
-- idx_pin_tenant_display, and itself) for a column that served neither
-- find path anyway — measured on a real rig: 21,925
-- updates, 0 HOT; EXPLAIN showed `?q=` using only the (tenant_id) prefix
-- of this index and sorting the result regardless, and `?scope=` never
-- touching a tenant-keyed index at all (its containment search has no
-- tenant predicate — RFC-0018 §11.12 already said as much). Dropped, not
-- merely left uncreated, so a database that already migrated past delta
-- 14 loses it too. See RFC-0018 §11.12 for the sort-instead-of-index plan
-- this leaves order=last_append with, and its measured cost.
DROP INDEX IF EXISTS idx_pin_tenant_last_append;

-- ─── RFC-0023: moving a namespace between tenants ──────────────────────
-- The audit trail for an operator's bulk move: one row per namespace the
-- move touched, written in the SAME transaction as the move itself
-- (cluster/pkg/postgres/namespacemove.go), and read back — never
-- recomputed — by a reversal. No column here is touched anywhere else,
-- so it carries no lock this file's header warns about ordering against.
--
-- Deliberately NO foreign key to statefs_tenant (RFC-0023 §6.2, Q3): a
-- FOREIGN KEY ... ON DELETE CASCADE would erase the record of a move the
-- moment the emptied source tenant is deleted, which is exactly when the
-- record matters most (a reversal must still be able to say WHY it
-- refuses); ON DELETE SET NULL would leave a row that can no longer say
-- where a namespace came from. Plain UUID columns, with the slugs
-- denormalised beside them (from_tenant_slug/to_tenant_slug) so a listing
-- or a reversal's error message never needs a tenant row that may no
-- longer exist to say which tenants were involved.
CREATE TABLE IF NOT EXISTS statefs_namespace_move (
    id                       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    batch_id                 UUID NOT NULL,
    namespace                TEXT NOT NULL,
    from_tenant_id           UUID NOT NULL,
    to_tenant_id             UUID NOT NULL,
    from_tenant_slug         TEXT NOT NULL,
    to_tenant_slug           TEXT NOT NULL,
    from_owner_membership_id UUID,
    to_owner_membership_id   UUID,
    from_scope               JSONB NOT NULL DEFAULT '{}'::jsonb,
    grants_before            JSONB NOT NULL DEFAULT '[]'::jsonb,
    grants_after             JSONB NOT NULL DEFAULT '[]'::jsonb,
    -- Team grants removed by this move. A reversal restores a row only
    -- when that team still exists. A later forward move does not (RFC-0039 §6.2).
    team_grants_before       JSONB NOT NULL DEFAULT '[]'::jsonb,
    moved_by                 TEXT NOT NULL,
    moved_at                 TIMESTAMPTZ NOT NULL DEFAULT now(),
    reversed_at              TIMESTAMPTZ,
    reversed_by              TEXT
);
-- A short free-text operator note: the
-- console's own credential is one shared operator login, not individual
-- accounts (moved_by/reversed_by are the literal "console"), so this is
-- how a human's "who/why" survives on the audit row instead of an acting
-- identity. Bounded (200 characters) at the API layer, never here.
ALTER TABLE statefs_namespace_move ADD COLUMN IF NOT EXISTS note TEXT NOT NULL DEFAULT '';
-- The same, for a REVERSAL: "why we put it back" is a different answer
-- from "why we moved it", and a reversal is the moment an operator most
-- wants a reason on the record. Its own column rather than overwriting
-- `note`, which must keep saying why the move happened.
ALTER TABLE statefs_namespace_move ADD COLUMN IF NOT EXISTS reversed_note TEXT NOT NULL DEFAULT '';
-- A table created before team grants does not gain this column from
-- CREATE TABLE IF NOT EXISTS. The default is an empty list, so a reversal
-- of an older move restores no team grant.
ALTER TABLE statefs_namespace_move ADD COLUMN IF NOT EXISTS team_grants_before JSONB NOT NULL DEFAULT '[]'::jsonb;
-- The console's history reads newest-first (moved_at); a reversal reads
-- every row of one batch together.
CREATE INDEX IF NOT EXISTS idx_namespace_move_batch ON statefs_namespace_move(batch_id);
CREATE INDEX IF NOT EXISTS idx_namespace_move_moved_at ON statefs_namespace_move(moved_at DESC);

-- D4-13: is this row's reported position the member's OWN CURRENT CLAIM, or
-- only what it last said BEFORE its latest registration? A registration
-- announces address, role and liveness and carries no position, so
-- RegisterInstance keeps the stored one (it is the promotion floor's
-- evidence about the dead primary). But a member that came back on a fresh
-- disk holds nothing, and until its first heartbeat lands nobody can tell
-- the two apart.
--
-- So a KEPT position records the role the member held when it reported
-- that position, and '' means the row speaks for itself (a fresh
-- registration, one that carried its own position, or any accepted
-- heartbeat since — every heartbeat clears this). Non-empty therefore
-- reads as "unconfirmed": the promotion pass refuses to PROMOTE on it.
-- 'PRIMARY' additionally says whose evidence it is — the row is still the
-- group's reference primary for judging every other candidate, even
-- though re-registration has since rewritten its role to REPLICA and the
-- group may have no term-ledger row naming it (a first primary seeded
-- through the register route was never installed by Promote).
ALTER TABLE statefs_cluster_node_instance
    ADD COLUMN IF NOT EXISTS position_kept_role TEXT NOT NULL DEFAULT '';

-- ─── namespace Updates: the per-member, per-namespace report that
-- replaces the D4-1 MarksCap-64 detail cap (RFC-0024) ──────────────────────
-- One row per (instance, namespace) a member has reported through
-- Heartbeat.Updates — never capped by MarksCap, which is the entire point:
-- a member with thousands of namespaces used to have detail (Marks/Sizes/
-- Indexes) for only its 64 largest by footprint; this table holds one row
-- per namespace a member has reported, whatever the group's size.
--
-- ON DELETE CASCADE on instance_id: a deregistered/purged instance's rows
-- carry no meaning without it (PurgeInstances/DeregisterInstance already
-- delete the instance row itself; nothing else here needs to know).
-- There is deliberately NO foreign key to statefs_cluster_namespace_pin —
-- a member's report and the pin's current owner can disagree for a beat
-- around a repin, and namespacemember.go reconciles that on the READ side
-- (every read joins the pin table), rather than with a constraint that
-- would refuse the write outright and so hide rows from the drift count
-- the member uses to notice lost state.
--
-- head is the namespace's position as the member reported it, the same
-- number the legacy marks_json blob carried in BOTH of a mark's fields
-- for a primary and for a replica alike; there is no separate `written`
-- column because there has never been a separate number to put in it.
CREATE TABLE IF NOT EXISTS statefs_cluster_namespace_member_state (
    instance_id  TEXT NOT NULL REFERENCES statefs_cluster_node_instance(instance_id) ON DELETE CASCADE,
    namespace    TEXT NOT NULL,
    head         BIGINT NOT NULL DEFAULT 0,
    -- NULL = this namespace's footprint has never been reported. Nullable
    -- for exactly the reason indexes_json is (see below): a NamespaceUpdate
    -- whose HasSizes is false (this beat was dirty by head or index state
    -- ALONE — see node/loops.go updatesSince) must leave whatever is
    -- already stored here untouched, and a NOT NULL DEFAULT 0 column
    -- cannot tell "never reported" from "reported as zero" apart — it
    -- would silently zero out a namespace's known footprint on every beat
    -- that happens to be dirty for a different reason. All six columns are
    -- written together or not at all (namespacemember.go's upsert), so
    -- checking any one of them for NULL answers "was sizes reported".
    rows          BIGINT,
    blocks        BIGINT,
    block_bytes   BIGINT,
    wal_bytes     BIGINT,
    total_bytes   BIGINT,
    avg_row_bytes BIGINT,
    -- NULL = this namespace's index state has never been reported (never
    -- confused with "reported, and empty": an Update whose HasIndexes is
    -- false must leave whatever is already stored here untouched — see
    -- namespacemember.go's upsert — so an empty object is a genuine report
    -- of "no open indexes", distinct from NULL's "never said".
    indexes_json JSONB,
    reported_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (instance_id, namespace)
);
-- The namespace index serves the per-namespace delete (a repin, or a name
-- pinned again after a delete) and the pin join every read makes.
CREATE INDEX IF NOT EXISTS idx_namespace_member_state_namespace ON statefs_cluster_namespace_member_state(namespace);

-- The reporting member's PROCESS life (RFC-0024 §6.7), as the member's own
-- heartbeat reports it: its start time in unix nanoseconds, or 0 for a
-- member that reports none. Instance ids are stable (StatefulSet pod
-- names), so the rows above outlive a member's restart; a member whose
-- volume was lost would come back under the same id holding NOTHING while
-- its old rows still claimed its old heads — blocking every promotion as
-- the reference primary, and clearing the floor on nothing as a candidate.
-- HeartbeatInstance compares this column against the beat's epoch and, on
-- a difference, deletes every namespace row of the instance in the same
-- statement. 0 is reserved for "the member sends no epoch", so a rollback
-- to such a build is a difference too and clears the rows it can no longer
-- speak for.
ALTER TABLE statefs_cluster_node_instance
    ADD COLUMN IF NOT EXISTS updates_epoch BIGINT NOT NULL DEFAULT 0;

-- the read rate (reads per second, per member):
-- the read-rate mirror of written_total above. Cumulative for the
-- reporting member's CURRENT process life, like written_total, node.
-- ReadMeter's own counters — a member restart resets both to 0, which
-- HeartbeatInstance just overwrites (no KEPT-on-registration semantics
-- like written_total's: these are pure telemetry, never promotion
-- evidence, so there is nothing worth preserving across a restart).
-- cluster/pkg/telemetry's sampler treats the resulting dip the same way
-- it already treats a written_total dip (risen's restart clamp): the tick
-- that sees it emits nothing, never a fabricated negative rate.
ALTER TABLE statefs_cluster_node_instance
    ADD COLUMN IF NOT EXISTS read_requests_total BIGINT NOT NULL DEFAULT 0;
ALTER TABLE statefs_cluster_node_instance
    ADD COLUMN IF NOT EXISTS read_rows_total BIGINT NOT NULL DEFAULT 0;

-- The sweeper's own liveness watermark (STAB-REP-6).
-- ReapInstances judged every instance from last_heartbeat alone, so the
-- first sweep after a DIRECTORY outage longer than the TTLs took every
-- instance ACTIVE -> SUSPECT -> DEAD in one pass -- primaries included --
-- and forced a fleet-wide, role-erasing re-registration and re-election
-- storm for members that were healthy the whole time and had simply had
-- nobody to report to. last_sweep_at is when the referee last judged; a
-- sweep that finds it older than the DEAD TTL knows the referee missed a
-- whole dead window, records grace_until = now + suspect TTL, and makes no liveness
-- transition until then, so every live member is heard again before any
-- is judged. One row, id 'instances'. Shared across directory replicas:
-- a standby taking the sweeper lock is not an outage.
CREATE TABLE IF NOT EXISTS statefs_cluster_sweep (
    id            TEXT PRIMARY KEY,
    last_sweep_at TIMESTAMPTZ NOT NULL,
    grace_until   TIMESTAMPTZ
);

-- ─── RFC-0029 (SR-48): a delete that finishes ──────────────────────────
-- One row per (namespace, member instance that did not confirm a delete).
-- Written in the SAME transaction that unpins the namespace and bumps the
-- group's settings_version (I-2). The unique key keeps one row per member
-- when two deletes of one name race. node_id is the GROUP (the settings
-- route's {id}); there is deliberately no foreign key to the instance
-- roster: a purged or deregistered member must not silently drop its
-- rows, only the operator's release route (or the member's own
-- confirmation) removes them.
CREATE TABLE IF NOT EXISTS statefs_pending_delete (
    id          UUID PRIMARY KEY,
    node_id     TEXT NOT NULL,
    instance_id TEXT NOT NULL,
    namespace   TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (node_id, instance_id, namespace)
);
CREATE INDEX IF NOT EXISTS idx_pending_delete_instance ON statefs_pending_delete(instance_id);
CREATE INDEX IF NOT EXISTS idx_pending_delete_namespace ON statefs_pending_delete(namespace);

-- I-6's after-clear window: when a namespace's LAST pending row clears,
-- the name stays unusable until `until`, so no signed entry for the old
-- namespace can still be valid when a new one takes the name.
CREATE TABLE IF NOT EXISTS statefs_namespace_quarantine (
    namespace TEXT PRIMARY KEY,
    until     TIMESTAMPTZ NOT NULL
);

-- Members that LEFT the roster without being released (RFC-0029 I-1/I-2):
-- PurgeInstances (a DEAD member silent past INSTANCE_PURGE_TTL) and
-- DeregisterInstance move a member here in the same statement that
-- deletes its roster row. fanoutDelete walks only the roster, so without
-- this a member gone longer than the purge TTL would get no pending row
-- for a namespace deleted meanwhile, and come back holding it. A teardown
-- writes a row for every departed member of the group. The record ends
-- when the member registers again (it is back on the roster) or when the
-- operator releases it.
CREATE TABLE IF NOT EXISTS statefs_departed_instance (
    instance_id TEXT PRIMARY KEY,
    node_id     TEXT NOT NULL,
    departed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_departed_instance_node ON statefs_departed_instance(node_id);

-- Instance ids the operator released (RFC-0029 §7): a later registration
-- under one is refused, so a disk that was not really lost cannot come
-- back without its rows and be promoted. The codebase records no actor on
-- operator mutations (they go to the events feed), so none is stored here.
CREATE TABLE IF NOT EXISTS statefs_retired_instance (
    instance_id TEXT PRIMARY KEY,
    node_id     TEXT NOT NULL,
    retired_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    reason      TEXT NOT NULL DEFAULT ''
);

-- ─── RFC-0031 (2026-11-30): accounts, self-service tenants, person invitations ───
-- An ACCOUNT is a person identity with a jwt_claims binding whose material
-- is {"iss","account"} (no tenant): one identity per (issuer, account key)
-- across every tenant it joins. It needs no table of its own.
--
-- self_service: the tenant was created by an account through
-- POST /api/v1/account/tenants. It is its own credential family (each such
-- tenant alone, api.tenantFamily), never the operator's NULL-creator family.
-- created_by_identity_id: the account that created it; the per-issuer
-- tenant quota counts these rows.
ALTER TABLE statefs_tenant ADD COLUMN IF NOT EXISTS self_service BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE statefs_tenant ADD COLUMN IF NOT EXISTS created_by_identity_id UUID REFERENCES statefs_identity(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS idx_tenant_created_by_identity ON statefs_tenant(created_by_identity_id)
    WHERE created_by_identity_id IS NOT NULL;

-- PERSON INVITATIONS: a link a tenant admin mints that seats the signed-in
-- account redeeming it. It mints no key and creates no identity (the
-- account already exists), so it is a separate table from
-- statefs_invitation, whose redemption creates an identity and a key and
-- which an older directory, rolled back, would otherwise misread.
-- email '' = anyone signed in; set = only that verified email.
-- uses_left counts down to 0 under a conditional update.
CREATE TABLE IF NOT EXISTS statefs_person_invitation (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   UUID NOT NULL REFERENCES statefs_tenant(id) ON DELETE CASCADE,
    token_hash  TEXT NOT NULL UNIQUE,               -- SHA-256(raw); the raw token is shown once
    email       TEXT NOT NULL DEFAULT '',
    is_admin    BOOLEAN NOT NULL DEFAULT false,
    uses_left   INTEGER NOT NULL DEFAULT 1,
    uses_total  INTEGER NOT NULL DEFAULT 1,
    created_by  UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL,
    revoked_at  TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_person_invitation_tenant ON statefs_person_invitation(tenant_id);
-- minted_by_seat: a tenant seat minted it (true) or the operator did
-- (false). created_by is SET NULL when the minting identity is deleted,
-- so this is what still tells a dead seat's link from the operator's.
ALTER TABLE statefs_person_invitation ADD COLUMN IF NOT EXISTS minted_by_seat BOOLEAN NOT NULL DEFAULT false;
CREATE TABLE IF NOT EXISTS statefs_person_invitation_redemption (
    invitation_id UUID NOT NULL REFERENCES statefs_person_invitation(id) ON DELETE CASCADE,
    identity_id   UUID NOT NULL REFERENCES statefs_identity(id) ON DELETE CASCADE,
    redeemed_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (invitation_id, identity_id)
);

-- ACCOUNT DISPLAY FACTS (RFC-0031): what the provider's VERIFIED id_token
-- says about an account, recorded at each sign-in so a person can tell
-- members apart (an account's username is opaque: acct-<local>-<hash>,
-- and stays the identity's name; these never replace it).
-- provider_email is set only when the token's email_verified is true;
-- provider_given_name, provider_family_name and provider_name are the
-- given_name, family_name and name claims; provider_username is
-- preferred_username, the provider's handle (not a statefs username).
-- All are written ONLY by the account path from a verified token
-- (postgres/accounts.go SetAccountProfile), never by a route body, and
-- never kept in labels, which invitations let a minter write. Display
-- only: no lookup, grant or exchange resolves through them.
ALTER TABLE statefs_identity ADD COLUMN IF NOT EXISTS provider_email TEXT NOT NULL DEFAULT '';
ALTER TABLE statefs_identity ADD COLUMN IF NOT EXISTS provider_given_name TEXT NOT NULL DEFAULT '';
ALTER TABLE statefs_identity ADD COLUMN IF NOT EXISTS provider_family_name TEXT NOT NULL DEFAULT '';
ALTER TABLE statefs_identity ADD COLUMN IF NOT EXISTS provider_name TEXT NOT NULL DEFAULT '';
ALTER TABLE statefs_identity ADD COLUMN IF NOT EXISTS provider_username TEXT NOT NULL DEFAULT '';

-- ─── Namespace trash (2026-11-30): soft delete with a retention window ───
-- DELETE /api/v1/cluster/namespaces/{ns} no longer tears a namespace down at
-- once. It stamps deleted_at / deleted_by / purge_after on the pin row and
-- cordons it; the row (and with it the name, the owner, the grants and the
-- data on every member) stays until purge_after, when the directory's sweep
-- runs the real teardown. See cluster/pkg/postgres/trash.go.
--
-- UPGRADE SAFETY: every column below is NULL or false for an existing row,
-- and the sweep only ever selects rows whose deleted_at IS NOT NULL. Applying
-- this migration marks nothing deleted and purges nothing.
--
-- deleted_by_membership_id is a plain TEXT column with no foreign key, for
-- the same reason created_by_membership_id above has none: the audit fact
-- must not vanish when the seat that made it is removed.
-- cordoned_before_delete records the cordon the namespace had when it was
-- deleted, so a restore puts back exactly that.
-- purge_claimed_at is the purge's lease (one runner at a time across
-- directory replicas) and its point of no return: once set, a restore is
-- refused, because the member-side delete may already have started.
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;
-- The access views (RFC-0039 §6.3) page a tenant's live pins in namespace
-- order. Without this index the page walks the pin primary key over every
-- tenant and filters (310,000 rows removed for one page in the review of
-- the routes, statefs #40).
CREATE INDEX IF NOT EXISTS idx_pin_tenant_live_ns ON statefs_cluster_namespace_pin(tenant_id, namespace) WHERE deleted_at IS NULL;
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS deleted_by_membership_id TEXT;
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS purge_after TIMESTAMPTZ;
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS cordoned_before_delete BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS purge_claimed_at TIMESTAMPTZ;
-- Partial: only trashed rows are ever looked up by purge_after, and they are
-- a tiny fraction of the table.
CREATE INDEX IF NOT EXISTS idx_pin_trash_purge_after ON statefs_cluster_namespace_pin(purge_after)
    WHERE deleted_at IS NOT NULL;

-- The tenant's retention window, in days, fixed into purge_after at the
-- moment of deletion (a later change never moves an existing date). Set by
-- the operator only (PUT /api/v1/cluster/tenants/{slug}/settings).
ALTER TABLE statefs_tenant ADD COLUMN IF NOT EXISTS namespace_retention_days INTEGER NOT NULL DEFAULT 30;
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_tenant_namespace_retention_days_range'
           AND conrelid = 'statefs_tenant'::regclass
    ) THEN
        ALTER TABLE statefs_tenant ADD CONSTRAINT statefs_tenant_namespace_retention_days_range
            CHECK (namespace_retention_days BETWEEN 1 AND 365);
    END IF;
END $$;

-- SPONSORED AGENTS (RFC-0031 phase 2).
--
-- An organization admin who signed in through an identity provider may
-- enroll agents (PKI only) in a self-service tenant. Each such agent seat
-- is sponsored by the minting seat and works only while that sponsor keeps
-- signing in (api/idtoken.go agentMintSponsor; postgres/sponsors.go).
--
-- last_signin_at: the last id_token exchange or account call by this
-- identity. Recorded for every identity that signs in through a provider;
-- read only for a sponsor.
ALTER TABLE statefs_identity ADD COLUMN IF NOT EXISTS last_signin_at TIMESTAMPTZ;
-- sponsor_signin: this seat (or the seat a token or invitation will make)
-- answers 403 sponsor_inactive while its sponsor has not signed in within
-- the sponsor's issuer's sponsor_max_idle. false on every seat made any
-- other way, so operator- and password-minted agents are unaffected.
ALTER TABLE statefs_membership ADD COLUMN IF NOT EXISTS sponsor_signin BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE statefs_invitation ADD COLUMN IF NOT EXISTS sponsor_signin BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE statefs_enrollment_token ADD COLUMN IF NOT EXISTS sponsor_signin BOOLEAN NOT NULL DEFAULT false;
-- The seat an id_token-minted enrollment token's redemption is sponsored
-- by. NULL on every other token.
ALTER TABLE statefs_enrollment_token ADD COLUMN IF NOT EXISTS sponsor_id UUID REFERENCES statefs_membership(id) ON DELETE SET NULL;
-- sponsored: the invitation was minted with a sponsor seat, so it redeems
-- only while that seat is live. sponsor_id alone cannot say it: it is SET
-- NULL when the seat is removed, which would read as "never sponsored".
-- A seat always sponsors what it mints (api sponsorMembership), so a row
-- with a creator or a sponsor was sponsored; only the operator mints
-- without one. Idempotent: it matches no row minted after this column.
ALTER TABLE statefs_invitation ADD COLUMN IF NOT EXISTS sponsored BOOLEAN NOT NULL DEFAULT false;
UPDATE statefs_invitation SET sponsored = true
 WHERE NOT sponsored AND (sponsor_id IS NOT NULL OR created_by IS NOT NULL);
CREATE INDEX IF NOT EXISTS idx_invitation_sponsor ON statefs_invitation(sponsor_id) WHERE sponsor_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_enrollment_token_sponsor ON statefs_enrollment_token(sponsor_id) WHERE sponsor_id IS NOT NULL;

-- SPONSORED CREDENTIALS (RFC-0034).
--
-- An api key or a public key minted from an identity-provider session
-- (the person's own, or one for an agent or service seat that person
-- sponsors) names the minting seat. It exchanges only while that seat is
-- live, its identity still holds an enabled provider binding, and its
-- last sign-in is inside the issuer's sponsor_max_idle
-- (api/sponsors.go refuseSponsoredCredential). ON DELETE CASCADE: when
-- the sponsor seat's row goes, so does the credential. NULL on every
-- credential minted any other way.
ALTER TABLE statefs_authenticator ADD COLUMN IF NOT EXISTS sponsor_id UUID REFERENCES statefs_membership(id) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS idx_authenticator_sponsor ON statefs_authenticator(sponsor_id) WHERE sponsor_id IS NOT NULL;

-- NAMESPACE TRANSFER (RFC-0036 step 3): one row per move of a namespace to
-- another node group. A worker drives it under a lease (lease_owner,
-- lease_until), so a directory restart resumes it. At most ONE transfer of a
-- namespace is not final: the partial unique index below is the guard, and
-- CreateTransfer answers ErrTransferRunning when it fires. No foreign key to
-- the node table: the history outlives a group.
CREATE TABLE IF NOT EXISTS statefs_cluster_namespace_transfer (
    id               UUID PRIMARY KEY,
    namespace        TEXT NOT NULL,
    kind             TEXT NOT NULL CHECK (kind IN ('move')),
    source_group     TEXT NOT NULL,
    target_group     TEXT NOT NULL,
    state            TEXT NOT NULL CHECK (state IN ('checking','copying','comparing','switching','done','failed','cancelled')),
    head             BIGINT,
    cordon_before    BOOLEAN NOT NULL,
    error            TEXT NOT NULL DEFAULT '',
    created_by       TEXT NOT NULL DEFAULT '',
    source_leader    TEXT NOT NULL DEFAULT '',
    target_leader    TEXT NOT NULL DEFAULT '',
    rows_copied      BIGINT NOT NULL DEFAULT 0,
    attempts         INT NOT NULL DEFAULT 0,
    import_started   BOOLEAN NOT NULL DEFAULT false,
    cancel_requested BOOLEAN NOT NULL DEFAULT false,
    tickets_end_at   TIMESTAMPTZ NOT NULL,
    compare_since    TIMESTAMPTZ,
    next_attempt_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    lease_owner      TEXT NOT NULL DEFAULT '',
    lease_until      TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at      TIMESTAMPTZ,
    -- Instance ids whose release call failed when the transfer ended. The
    -- worker repeats the call (release_next_at, release_attempts) until it
    -- works or the member is gone: a prepared source stays frozen until then.
    release_owed     TEXT[] NOT NULL DEFAULT '{}',
    release_attempts INT NOT NULL DEFAULT 0,
    release_next_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT namespace_transfer_groups_differ CHECK (source_group <> target_group)
);
ALTER TABLE statefs_cluster_namespace_transfer ADD COLUMN IF NOT EXISTS release_owed TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE statefs_cluster_namespace_transfer ADD COLUMN IF NOT EXISTS release_attempts INT NOT NULL DEFAULT 0;
ALTER TABLE statefs_cluster_namespace_transfer ADD COLUMN IF NOT EXISTS release_next_at TIMESTAMPTZ NOT NULL DEFAULT now();
DO $$ BEGIN
    ALTER TABLE statefs_cluster_namespace_transfer
        ADD CONSTRAINT namespace_transfer_groups_differ CHECK (source_group <> target_group);
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;
CREATE UNIQUE INDEX IF NOT EXISTS uq_namespace_transfer_active
    ON statefs_cluster_namespace_transfer(namespace)
    WHERE state IN ('checking','copying','comparing','switching');
CREATE INDEX IF NOT EXISTS idx_namespace_transfer_ns ON statefs_cluster_namespace_transfer(namespace, created_at DESC);

-- A copy that stays in a group after a move, or after a copy that failed
-- (RFC-0036 §4.2). The old group must never serve it again; step 5 deletes it.
CREATE TABLE IF NOT EXISTS statefs_cluster_namespace_leftover (
    namespace   TEXT NOT NULL,
    group_id    TEXT NOT NULL,
    transfer_id UUID NOT NULL,
    reason      TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (namespace, group_id)
);
-- The pin's incarnation when the copy was recorded; NULL = not known (never the same life).
ALTER TABLE statefs_cluster_namespace_leftover ADD COLUMN IF NOT EXISTS incarnation UUID;

-- TEAMS (RFC-0039). A team is a set of seats in one tenant. A team grant
-- is access on one namespace for every seat of that team. A direct grant
-- on the same seat and namespace wins whole. Access none is a direct
-- grant only, and it is no access. The composite foreign keys keep a
-- seat of another tenant out of the team. A team grant has no foreign
-- key to the pin: the resolver reads it only when its incarnation is the
-- pin's incarnation, and the pin is in the team's tenant.
--
-- UNIQUE (id, tenant_id) on statefs_membership is what the team-member
-- foreign key targets. id is already unique. PostgreSQL still requires
-- the pair to be a declared key.

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_membership_id_tenant_id_key'
           AND conrelid = 'statefs_membership'::regclass
    ) THEN
        ALTER TABLE statefs_membership
            ADD CONSTRAINT statefs_membership_id_tenant_id_key UNIQUE (id, tenant_id);
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS statefs_team (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  UUID NOT NULL REFERENCES statefs_tenant(id) ON DELETE CASCADE,
    name       TEXT NOT NULL,
    created_by UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, name),
    UNIQUE (id, tenant_id),
    CONSTRAINT statefs_team_name_values CHECK (
        name <> ''
        AND lower(name) <> 'direct'
        AND name = regexp_replace(name, '^[[:space:]]+|[[:space:]]+$', '', 'g')
        AND name = normalize(name, NFC)
        AND name !~ '[[:cntrl:]]'
        AND name !~ U&'[\00ad\200b-\200f\202a-\202e\2060-\2064\2066-\206f\feff]'
        AND name !~ U&'(^[\00a0\1680\2000-\200a\2028\2029\202f\205f\3000]|[\00a0\1680\2000-\200a\2028\2029\202f\205f\3000]$)'
    )
);

-- A table created before this check does not gain it from CREATE TABLE
-- IF NOT EXISTS. Replace the check so an existing table stores the same
-- names the directory accepts: trimmed, NFC, not direct in any case, and
-- no control or zero-width character.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_team_name_values'
           AND conrelid = 'statefs_team'::regclass
    ) THEN
        ALTER TABLE statefs_team DROP CONSTRAINT statefs_team_name_values;
    END IF;
    ALTER TABLE statefs_team
        ADD CONSTRAINT statefs_team_name_values
        CHECK (
            name <> ''
            AND lower(name) <> 'direct'
            AND name = regexp_replace(name, '^[[:space:]]+|[[:space:]]+$', '', 'g')
            AND name = normalize(name, NFC)
            AND name !~ '[[:cntrl:]]'
            AND name !~ U&'[\00ad\200b-\200f\202a-\202e\2060-\2064\2066-\206f\feff]'
        AND name !~ U&'(^[\00a0\1680\2000-\200a\2028\2029\202f\205f\3000]|[\00a0\1680\2000-\200a\2028\2029\202f\205f\3000]$)'
        );
END $$;

CREATE TABLE IF NOT EXISTS statefs_team_member (
    team_id       UUID NOT NULL,
    membership_id UUID NOT NULL,
    tenant_id     UUID NOT NULL,
    added_by      UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (team_id, membership_id),
    FOREIGN KEY (team_id, tenant_id) REFERENCES statefs_team(id, tenant_id) ON DELETE CASCADE,
    FOREIGN KEY (membership_id, tenant_id) REFERENCES statefs_membership(id, tenant_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS statefs_team_grant (
    team_id     UUID NOT NULL REFERENCES statefs_team(id) ON DELETE CASCADE,
    namespace   TEXT NOT NULL,
    access      TEXT NOT NULL DEFAULT 'read' CHECK (access IN ('read', 'write')),
    kinds       JSONB NOT NULL DEFAULT '[]'::jsonb,
    incarnation UUID NOT NULL,
    created_by  UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (team_id, namespace)
);

CREATE INDEX IF NOT EXISTS statefs_team_member_seat ON statefs_team_member (membership_id);
CREATE INDEX IF NOT EXISTS statefs_team_grant_ns ON statefs_team_grant (namespace);

-- A direct grant may be none. A team grant may not: its own CHECK stays
-- read | write. Existing rows are read or write, so the check can be
-- validated.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_grant_access_values'
           AND conrelid = 'statefs_grant'::regclass
    ) THEN
        -- NOT VALID: new and changed rows are checked at once, but the
        -- schema run does not scan the rows already stored. A row with
        -- another value would otherwise stop the directory from starting.
        -- An operator validates the old rows later:
        --   ALTER TABLE statefs_grant VALIDATE CONSTRAINT statefs_grant_access_values;
        ALTER TABLE statefs_grant
            ADD CONSTRAINT statefs_grant_access_values
            CHECK (access IN ('read', 'write', 'none')) NOT VALID;
    END IF;
END $$;

COMMENT ON COLUMN statefs_grant.access IS 'read, write, or none. none is a direct grant and it gives no access.';

-- incarnation is the pin's life. A grant written before this column
-- takes the pin that has this name now, including a trashed pin.
-- A grant whose pin is already gone takes a new value, so it matches
-- no later pin. New writes store the pin's value themselves.
ALTER TABLE statefs_grant ADD COLUMN IF NOT EXISTS incarnation UUID;
UPDATE statefs_grant g
   SET incarnation = p.incarnation
  FROM statefs_cluster_namespace_pin p
 WHERE g.namespace = p.namespace
   AND g.incarnation IS NULL;
UPDATE statefs_grant SET incarnation = gen_random_uuid() WHERE incarnation IS NULL;
ALTER TABLE statefs_grant ALTER COLUMN incarnation SET NOT NULL;

COMMENT ON COLUMN statefs_grant.incarnation IS 'The pin life this grant belongs to. A later pin of the same name has another value, so this row gives nothing there.';

-- One row per (membership_id, namespace). A direct row wins, including
-- none, which is stored with empty access so a listing can ignore it.
-- With no direct row, the teams combine: write if any team grants write,
-- else read. Kinds are the write teams' kinds, in byte order of the
-- team name, first occurrence, no repeats. Source is ["direct"] or the
-- team names in that same byte order (COLLATE "C", as Go compares).
-- A team grant whose incarnation is not the pin's gives nothing. A
-- direct grant whose incarnation is not the pin's gives nothing. A
-- direct grant from another life does not hide a team grant. A pin
-- in another tenant gives nothing. A trashed pin gives nothing, so a
-- grant count matches the listing. This matches ResolveGrant
-- (cluster/teams.go). That function is the test oracle. The request
-- path reads this view.
CREATE OR REPLACE VIEW statefs_effective_grant AS
SELECT g.membership_id,
       g.namespace,
       CASE WHEN g.access = 'write' THEN 'write'
            WHEN g.access = 'read' THEN 'read'
            ELSE '' END AS access,
       CASE WHEN g.access = 'write' THEN g.kinds ELSE '[]'::jsonb END AS kinds,
       '["direct"]'::jsonb AS source
  FROM statefs_grant g
  JOIN statefs_cluster_namespace_pin p
    ON p.namespace = g.namespace
   AND p.incarnation = g.incarnation
   AND p.deleted_at IS NULL
UNION ALL
SELECT tm.membership_id,
       tg.namespace,
       CASE WHEN bool_or(tg.access = 'write') THEN 'write' ELSE 'read' END AS access,
       (
         SELECT COALESCE(jsonb_agg(s.kind ORDER BY s.first_ord), '[]'::jsonb)
           FROM (
             SELECT seq.kind, min(seq.ord) AS first_ord
               FROM (
                 SELECT ek.kind,
                        row_number() OVER (ORDER BY t2.name COLLATE "C", ek.n) AS ord
                   FROM statefs_team_member tm2
                   JOIN statefs_team t2
                     ON t2.id = tm2.team_id
                    AND t2.tenant_id = tm2.tenant_id
                    AND t2.name <> ''
                   JOIN statefs_team_grant tg2
                     ON tg2.team_id = t2.id
                    AND tg2.namespace = tg.namespace
                    AND tg2.access = 'write'
                   JOIN statefs_cluster_namespace_pin p2
                     ON p2.namespace = tg2.namespace
                    AND p2.tenant_id = t2.tenant_id
                    AND p2.incarnation = tg2.incarnation
                    AND p2.deleted_at IS NULL
                   CROSS JOIN LATERAL jsonb_array_elements_text(tg2.kinds)
                     WITH ORDINALITY AS ek(kind, n)
                  WHERE tm2.membership_id = tm.membership_id
                    AND ek.kind <> ''
               ) seq
              GROUP BY seq.kind
           ) s
       ) AS kinds,
       (
         SELECT COALESCE(jsonb_agg(n.name ORDER BY n.name COLLATE "C"), '[]'::jsonb)
           FROM (
             SELECT DISTINCT t2.name
               FROM statefs_team_member tm2
               JOIN statefs_team t2
                 ON t2.id = tm2.team_id
                AND t2.tenant_id = tm2.tenant_id
                AND t2.name <> ''
               JOIN statefs_team_grant tg2
                 ON tg2.team_id = t2.id
                AND tg2.namespace = tg.namespace
                AND tg2.access IN ('read', 'write')
               JOIN statefs_cluster_namespace_pin p2
                 ON p2.namespace = tg2.namespace
                AND p2.tenant_id = t2.tenant_id
                AND p2.incarnation = tg2.incarnation
                AND p2.deleted_at IS NULL
              WHERE tm2.membership_id = tm.membership_id
           ) n
       ) AS source
  FROM statefs_team_member tm
  JOIN statefs_team t
    ON t.id = tm.team_id
   AND t.tenant_id = tm.tenant_id
   AND t.name <> ''
  JOIN statefs_team_grant tg
    ON tg.team_id = t.id
   AND tg.access IN ('read', 'write')
  JOIN statefs_cluster_namespace_pin p
    ON p.namespace = tg.namespace
   AND p.tenant_id = t.tenant_id
   AND p.incarnation = tg.incarnation
   AND p.deleted_at IS NULL
 WHERE NOT EXISTS (
       SELECT 1
         FROM statefs_grant dg
        WHERE dg.membership_id = tm.membership_id
          AND dg.namespace = tg.namespace
          AND dg.incarnation = p.incarnation
 )
 GROUP BY tm.membership_id, tg.namespace;
