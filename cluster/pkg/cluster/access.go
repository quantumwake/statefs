// access.go — the one rule for what a seat may do on a namespace of its
// own tenant (RFC-0039 §6.3 rule 1, rule 7). The ticket (api/identity.go
// handleTicket) and the access views (api/access.go) both call it, and the
// store test of the views (postgres/access_pg_test.go) applies it to the
// facts it reads, so the views cannot drift from the ticket.
//
// It decides access only. The kinds come from the namespace rules
// (AllowedKinds.ForWriter) and the effective grant (ResolveGrant / the view
// statefs_effective_grant).
package cluster

// NeedsGrant answers whether a seat must hold a grant (or a sponsorship)
// to reach a namespace: owned by another seat, or made by an application.
// A pin with no owner and no creator is open to the organization.
func NeedsGrant(owner *string, createdByApp bool, membershipID string) bool {
	if owner != nil {
		return *owner != membershipID
	}

	return createdByApp
}

// SponsorFor answers the sponsorship a seat holds on a namespace's owner:
// "read", "own", or "" when it sponsors nothing there. ownerSponsor and
// sponsorAccess are the owner's sponsor and the access its invitation gave.
func SponsorFor(owner *string, membershipID, ownerSponsor, sponsorAccess string) string {
	if owner == nil || membershipID == "" || *owner == membershipID || ownerSponsor != membershipID {
		return ""
	}

	if sponsorAccess != "read" && sponsorAccess != "own" {
		return ""
	}

	return sponsorAccess
}

// SponsorGrant maps a sponsorship to the grant it stands in for: own reads
// and writes like the owner, read only reads.
func SponsorGrant(access string) string {
	if access == "own" {
		return GrantWrite
	}

	if access == "read" {
		return GrantRead
	}

	return ""
}

// SeatAccess is what a seat may do on a namespace of its own tenant:
// write, read, or "". An administrator and a seat on a pin that needs no
// grant write. Else a sponsorship gives what it gives, and the effective
// grant can give more, never less. sponsor and grant are reads; each runs
// only when the answer needs it, so the ticket's hot path stays as it was.
func SeatAccess(gated, admin bool, sponsor func() string, grant func() (string, error)) (string, error) {
	if !gated || admin {
		return GrantWrite, nil
	}

	access := sponsor()
	if access == GrantWrite {
		return access, nil
	}

	granted, err := grant()
	if err != nil {
		return "", err
	}

	if access == "" || granted == GrantWrite {
		return granted, nil
	}

	return access, nil
}

// AccessCovers answers whether an access covers a ticket verb: write covers
// both verbs, read covers read, and anything else covers nothing.
func AccessCovers(access, verb string) bool {
	if verb == GrantWrite {
		return access == GrantWrite
	}

	return verb == GrantRead && (access == GrantRead || access == GrantWrite)
}
