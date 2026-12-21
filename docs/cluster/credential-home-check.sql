-- credential-home-check.sql: who must get a new way to sign in when the
-- directory upgrades to the release where a password or a key signs in only
-- to the tenant where it was made (PERMISSIONS.md §1b). The full procedure
-- is in UPGRADE-CREDENTIAL-HOME.md.
--
-- Counts, one line for each finding:
--   psql "$DATABASE_URL" -f docs/cluster/credential-home-check.sql
-- Names, one line for each sign-in or seat:
--   psql "$DATABASE_URL" -v names=1 -f docs/cluster/credential-home-check.sql
--
-- It runs in a read-only transaction and changes nothing. It prints no
-- password, no key and no hash. The list has the names of people and
-- tenants, so keep it private.
--
-- The findings:
--   1  a person or agent whose sign-in to a tenant stops
--   2  the part of 1 with no other way in to that tenant
--   3  a tenant whose last administrator has no sign-in left
--   4  a tenant whose last administrator has only the identity provider left
--   5  operator staff: a seat in _cluster and a seat in a tenant
-- used_last_30_days (1 and 2): how many of them used such a sign-in lately.
-- "Administrator" means an administrator seat with a sign-in that carries
-- `manage`. The database does not say whether the identity provider still
-- works, or which capabilities it gives: test one sign-in for each line of 4.
--
-- Run it before the upgrade. Run it again after the last old directory pod
-- stopped and the new passwords are set: findings 2, 3 and 4 then say who
-- still needs a way in.
--
-- It cannot see a seat that an earlier release deleted. See the limits in
-- UPGRADE-CREDENTIAL-HOME.md.
\set ON_ERROR_STOP on
BEGIN TRANSACTION READ ONLY;
WITH a AS (
    -- each credential that can sign in. to_jsonb reads password_stamp also
    -- where the column does not exist yet.
    SELECT c.id, c.identity_id, c.kind, c.label, c.caps, c.sponsor_id, c.created_at, c.material, c.minted_in_tenant_id,
           coalesce(to_jsonb(c)->>'password_stamp', '') AS password_stamp
      FROM statefs_authenticator c
     WHERE c.kind IN ('password', 'api_key', 'public_key')
       AND (c.expires_at IS NULL OR c.expires_at > now())
), homed AS (
    -- home: the tenant where the credential was made, NULL when the data
    -- does not prove it. The same text as credentialHomeSQL in
    -- cluster/pkg/postgres/credentialhome.go; a test compares the two.
    SELECT a.id, a.identity_id, a.kind, a.label, a.caps, a.sponsor_id, a.minted_in_tenant_id AS stamp,
    -- rule
(CASE WHEN (a.minted_in_tenant_id IS NOT NULL AND (a.kind <> 'password' OR a.password_stamp = encode(sha256(convert_to(a.material, 'UTF8')), 'hex'))) THEN a.minted_in_tenant_id ELSE (
	SELECT hs.tenant_id
	  FROM (SELECT m.id, m.tenant_id, m.created_at FROM statefs_membership m
	         WHERE m.identity_id = a.identity_id ORDER BY m.created_at, m.id LIMIT 1) hs
	  JOIN statefs_identity hi ON hi.id = a.identity_id
	  JOIN statefs_tenant ht ON ht.id = hs.tenant_id
	 WHERE hs.created_at <= hi.created_at + interval '1 minute'
	   AND (a.kind = 'password' OR ht.slug <> '_cluster')
	   AND NOT EXISTS (SELECT 1 FROM statefs_membership o
	                    WHERE o.identity_id = a.identity_id AND o.id <> hs.id
	                      AND (a.kind = 'password' OR o.created_at <= a.created_at))
	) END)
    -- end of the rule
           AS home
      FROM a
), seat AS (
    -- each live seat
    SELECT m.id, m.identity_id, m.tenant_id, m.is_admin, i.username, i.kind AS identity_kind, t.slug, t.self_service,
           t.created_by_membership_id AS made_by
      FROM statefs_membership m
      JOIN statefs_identity i ON i.id = m.identity_id
      JOIN statefs_tenant t ON t.id = m.tenant_id
     WHERE m.retired_at IS NULL
), sign_in AS (
    -- each seat that a credential opens in the earlier release. stays: it
    -- opens it in the new release too.
    SELECT h.id AS credential_id, h.kind, h.label, h.home, s.id AS seat_id, s.identity_id, s.tenant_id, s.slug, s.username,
           s.identity_kind, s.is_admin, h.home IS NOT DISTINCT FROM s.tenant_id AS stays,
           s.is_admin AND h.sponsor_id IS NULL
             AND (h.kind = 'password' OR 'manage' = ANY (string_to_array(h.caps, ','))) AS administers
      FROM homed h
      JOIN seat s ON s.identity_id = h.identity_id
      LEFT JOIN statefs_tenant mt ON mt.id = h.stamp
     WHERE (h.kind = 'public_key' OR s.made_by IS NULL)
       AND (h.sponsor_id IS NULL OR s.tenant_id = h.stamp)
       AND CASE
             WHEN h.kind = 'password' THEN true
             WHEN s.slug = '_cluster' THEN coalesce(mt.slug = '_cluster', false)
             WHEN h.stamp IS NULL THEN true
             WHEN mt.slug = '_cluster' THEN false
             WHEN s.self_service OR mt.self_service THEN s.tenant_id = mt.id
             ELSE s.made_by IS NOT DISTINCT FROM mt.created_by_membership_id
           END
), provider AS (
    -- each seat that an identity provider sign-in opens: an account's in
    -- its own seats, a mapped binding's in the tenant that it names
    SELECT DISTINCT s.identity_id, s.tenant_id, s.is_admin
      FROM statefs_authenticator b
      JOIN seat s ON s.identity_id = b.identity_id
     WHERE b.kind = 'jwt_claims' AND b.disabled_at IS NULL AND (b.expires_at IS NULL OR b.expires_at > now())
       AND s.slug <> '_cluster'
       AND CASE WHEN b.minted_in_tenant_id IS NULL THEN s.made_by IS NULL ELSE b.minted_in_tenant_id = s.tenant_id END
), found AS (
    SELECT 1 AS finding, g.slug AS tenant, g.username, g.identity_kind, g.kind AS credential, g.label, g.credential_id,
           CASE WHEN g.home IS NULL THEN 'the data does not say where it was made' ELSE 'made in another tenant' END AS reason,
           EXISTS (SELECT 1 FROM statefs_token_issue u
                    WHERE u.authenticator_id = g.credential_id AND u.membership_id = g.seat_id
                      AND u.issued_at > now() - interval '30 days') AS used_last_30_days,
           g.identity_id, g.tenant_id
      FROM sign_in g
     WHERE NOT g.stays
    UNION ALL
    -- each administrator that signs in to the tenant now, when the new
    -- release leaves none that does so with a password or a key
    SELECT DISTINCT CASE WHEN EXISTS (SELECT 1 FROM provider p WHERE p.tenant_id = g.tenant_id AND p.is_admin) THEN 4 ELSE 3 END,
           g.slug, g.username, g.identity_kind, NULL, NULL, NULL::uuid, NULL, NULL::boolean, g.identity_id, g.tenant_id
      FROM sign_in g
     WHERE g.administers
       AND NOT EXISTS (SELECT 1 FROM sign_in k WHERE k.tenant_id = g.tenant_id AND k.administers AND k.stays)
    UNION ALL
    SELECT 5, s.slug, s.username, s.identity_kind, NULL, NULL, NULL, NULL, NULL, s.identity_id, s.tenant_id
      FROM seat c
      JOIN seat s ON s.identity_id = c.identity_id AND s.slug <> '_cluster'
     WHERE c.slug = '_cluster'
), listed AS (
    SELECT f.*,
           coalesce((SELECT string_agg(DISTINCT k.slug, ', ' ORDER BY k.slug) FROM sign_in k
                      WHERE k.identity_id = f.identity_id AND k.stays
                        AND (f.credential_id IS NULL OR k.credential_id = f.credential_id)), 'nowhere') AS signs_in_after_to,
           CASE WHEN EXISTS (SELECT 1 FROM sign_in k WHERE k.identity_id = f.identity_id AND k.tenant_id = f.tenant_id AND k.stays)
                THEN 'a password or a key'
                WHEN EXISTS (SELECT 1 FROM provider p WHERE p.identity_id = f.identity_id AND p.tenant_id = f.tenant_id)
                THEN 'the identity provider'
                ELSE 'none' END AS way_in_left
      FROM found f
), line (finding, what) AS (
    VALUES (1, 'a person or agent whose sign-in to a tenant stops'),
           (2, 'of these: no other way in to that tenant'),
           (3, 'a tenant whose last administrator has no sign-in left'),
           (4, 'a tenant whose last administrator has only the identity provider left'),
           (5, 'operator staff: a seat in _cluster and a seat in a tenant')
)
\if :{?names}
SELECT l.finding, w.what, l.tenant, l.username, l.identity_kind, l.credential, l.label, l.reason,
       l.signs_in_after_to, l.way_in_left, l.used_last_30_days, l.credential_id
  FROM listed l
  JOIN line w ON w.finding = l.finding
 ORDER BY l.finding, l.tenant, l.username, l.credential, l.credential_id;
\else
SELECT w.finding, w.what,
       count(DISTINCT l.identity_id) AS people_and_agents,
       count(DISTINCT l.tenant_id) AS tenants,
       CASE WHEN w.finding <= 2 THEN count(DISTINCT l.identity_id) FILTER (WHERE l.used_last_30_days)
       END AS used_last_30_days
  FROM line w
  LEFT JOIN listed l ON l.finding = w.finding OR (w.finding = 2 AND l.finding = 1 AND l.way_in_left = 'none')
 GROUP BY w.finding, w.what
 ORDER BY w.finding;
\endif
ROLLBACK;
