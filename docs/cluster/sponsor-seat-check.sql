-- sponsor-seat-check.sql: two read-only lists.
--
--   1. Live seats whose sponsor is retired, or whose sponsor itself has
--      a sponsor.
--   2. Live seats that have a sponsor and are administrators.
--
--   psql "$DATABASE_URL" -f docs/cluster/sponsor-seat-check.sql
--
-- It runs in a read-only transaction and changes nothing. It prints no
-- password, no key and no hash. The lists have names, so keep them private.
-- Run this check before you upgrade. A person demotes or removes each
-- seat the lists name.

BEGIN TRANSACTION READ ONLY;

SELECT i.username AS member, i.kind, t.slug AS tenant,
       coalesce(si.username, '') AS sponsor
  FROM statefs_membership m
  JOIN statefs_identity i ON i.id = m.identity_id
  JOIN statefs_tenant t ON t.id = m.tenant_id
  LEFT JOIN statefs_membership sp ON sp.id = m.sponsor_id
  LEFT JOIN statefs_identity si ON si.id = sp.identity_id
 WHERE m.retired_at IS NULL
   AND m.sponsor_id IS NOT NULL
   AND (sp.retired_at IS NOT NULL OR sp.sponsor_id IS NOT NULL)
 ORDER BY t.slug, i.username;

SELECT i.username AS member, i.kind, t.slug AS tenant,
       coalesce(si.username, '') AS sponsor
  FROM statefs_membership m
  JOIN statefs_identity i ON i.id = m.identity_id
  JOIN statefs_tenant t ON t.id = m.tenant_id
  LEFT JOIN statefs_membership sp ON sp.id = m.sponsor_id
  LEFT JOIN statefs_identity si ON si.id = sp.identity_id
 WHERE m.retired_at IS NULL
   AND m.sponsor_id IS NOT NULL
   AND m.is_admin
 ORDER BY t.slug, i.username;

COMMIT;
