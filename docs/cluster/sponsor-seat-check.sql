-- sponsor-seat-check.sql: live seats whose sponsor is retired, or whose
-- sponsor itself has a sponsor.
--
--   psql "$DATABASE_URL" -f docs/cluster/sponsor-seat-check.sql
--
-- It runs in a read-only transaction and changes nothing. It prints no
-- password, no key and no hash. The list has names, so keep it private.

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
   AND (sp.id IS NULL OR sp.retired_at IS NOT NULL OR sp.sponsor_id IS NOT NULL)
 ORDER BY t.slug, i.username;

COMMIT;
