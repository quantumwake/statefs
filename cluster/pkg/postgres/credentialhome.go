// credentialhome.go: the HOME of a credential, the one tenant where a
// password, an API key or a public key signs in.
//
// The home is the tenant where the credential was made. Each mint writes
// it (minted_in_tenant_id). A row that carries no stamp gets its home from
// what the store can prove, and none when the store cannot prove it. A
// credential with no home signs in nowhere.
//
// jwt_claims bindings are outside this file: an identity provider vouches
// for them, and an account's binding is made in no tenant.
package postgres

import (
	"context"
	"database/sql"
	"fmt"
)

// passwordStampSQL is the stamp of the password in row a. A password row
// is updated in place, so its tenant stamp counts only for the password it
// was written with: a build that predates the stamp replaces the password
// and leaves minted_in_tenant_id behind. Then the two no longer match, and
// the row reads as unstamped.
const passwordStampSQL = `encode(sha256(convert_to(a.material, 'UTF8')), 'hex')`

// stampedSQL: row a carries a stamp of the tenant it was made in.
const stampedSQL = `(a.minted_in_tenant_id IS NOT NULL AND (a.kind <> 'password' OR a.password_stamp = ` + passwordStampSQL + `))`

// credentialHomeSQL answers the home of row a (statefs_authenticator), or
// NULL when it is not known. docs/cluster/credential-home-check.sql carries
// the same text (TestCredentialHomeCheckHasTheRule).
//
// A row with no stamp has a home only when all of this is true:
//   - the identity's first seat still exists (a retired seat counts), and
//     it was made together with the identity (in one minute);
//   - a password: the identity has no other seat at all, live or retired.
//     The age of the row proves nothing, because a password is replaced in
//     place and keeps the age of the first one;
//   - a key: no other seat is as old as the key, so no other tenant could
//     have made it. No build replaces a key in place, so its age is true.
//
// Then the home is the tenant of that first seat. An unstamped key never
// has _cluster as its home: a key enters the cluster plane only when it
// was minted there, and that is always stamped (RFC-0019 review F2).
//
// A limit: a seat that a build before this rule deleted leaves no row, so
// it cannot be seen here. The upgrade procedure covers it
// (docs/cluster/UPGRADE-CREDENTIAL-HOME.md).
const credentialHomeSQL = `(CASE WHEN ` + stampedSQL + ` THEN a.minted_in_tenant_id ELSE (
	SELECT hs.tenant_id
	  FROM (SELECT m.id, m.tenant_id, m.created_at FROM statefs_membership m
	         WHERE m.identity_id = a.identity_id ORDER BY m.created_at, m.id LIMIT 1) hs
	  JOIN statefs_identity hi ON hi.id = a.identity_id
	  JOIN statefs_tenant ht ON ht.id = hs.tenant_id
	 WHERE hs.created_at <= hi.created_at + interval '1 minute'
	   AND (a.kind = 'password' OR ht.slug <> '` + ClusterTenantSlug + `')
	   AND NOT EXISTS (SELECT 1 FROM statefs_membership o
	                    WHERE o.identity_id = a.identity_id AND o.id <> hs.id
	                      AND (a.kind = 'password' OR o.created_at <= a.created_at))
	) END)`

// stampHomeSQL writes the home of each unstamped row that has one. The
// caller adds which rows, in terms of a.
const stampHomeSQL = `UPDATE statefs_authenticator a
	    SET minted_in_tenant_id = ` + credentialHomeSQL + `,
	        password_stamp = CASE WHEN a.kind = 'password' THEN ` + passwordStampSQL + ` ELSE '' END
	  WHERE NOT ` + stampedSQL + ` AND ` + credentialHomeSQL + ` IS NOT NULL AND `

// keepPasswordHome runs before an identity that may exist already gets a
// seat, in the same transaction. A second seat takes away the proof of an
// unstamped password's home, so the home is written first. Without this an
// administrator who gives somebody a seat would end that person's sign-in
// to another tenant. A key needs no such step: a later seat is younger
// than the key.
func keepPasswordHome(ctx context.Context, tx *sql.Tx, identityID string) error {
	if _, err := tx.ExecContext(ctx, stampHomeSQL+`a.identity_id = $1 AND a.kind = 'password'`, identityID); err != nil {
		return fmt.Errorf("keep the password's home: %w", err)
	}

	return nil
}

// settleUnstamped gives the unstamped credentials of tenantID's members
// their home for good, before a seat there is removed. The proof of an
// unstamped home is the identity's seats, so a removal can destroy it or
// change what it says. A credential with a home is stamped with it. One
// with no home signs in nowhere, and it is deleted, so that it does not
// come back when the seats change. identityID "" is every member of the
// tenant.
func settleUnstamped(ctx context.Context, tx *sql.Tx, tenantID, identityID string) error {
	const mine = `a.kind IN ('password', 'api_key', 'public_key')
	   AND a.identity_id IN (SELECT identity_id FROM statefs_membership
	                          WHERE tenant_id = $1 AND ($2 = '' OR identity_id::text = $2))`

	steps := []struct{ what, q string }{
		{"stamp", stampHomeSQL + mine},
		{"delete", `DELETE FROM statefs_authenticator a WHERE NOT ` + stampedSQL + ` AND ` + mine},
	}
	for _, step := range steps {
		if _, err := tx.ExecContext(ctx, step.q, tenantID, identityID); err != nil {
			return fmt.Errorf("settle unstamped credentials: %s: %w", step.what, err)
		}
	}

	return nil
}
