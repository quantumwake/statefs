package api_test

// access_fake_test.go — the fake store's access views. It reads the same
// facts as postgres/access.go from the fake's maps, and it keeps the same
// reach, so a route test sees the pages the store would answer.

import (
	"context"
	"sort"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

func (f *fakeIdentity) SeatAccess(ctx context.Context, tenantID, membershipID, after string, limit int) (postgres.AccessPage, error) {
	if f.accessErr != nil {
		return postgres.AccessPage{}, f.accessErr
	}

	m, ok := f.memberships[membershipID]
	if !ok || m.TenantID != tenantID || m.RetiredAt != nil {
		return postgres.AccessPage{Facts: []postgres.AccessFact{}}, nil
	}

	var names []string
	for ns, rec := range f.owners {
		if rec[0] == tenantID && ns > after && !f.trashed(ns) && f.reaches(ctx, membershipID, ns) {
			names = append(names, ns)
		}
	}

	sort.Strings(names)
	names, next := fakePage(names, limit)
	facts := make([]postgres.AccessFact, 0, len(names))
	for _, ns := range names {
		facts = append(facts, f.accessFact(ctx, membershipID, ns))
	}

	return postgres.AccessPage{Facts: facts, Next: next}, nil
}

func (f *fakeIdentity) NamespaceAccess(ctx context.Context, tenantID, namespace, username, after string, limit int) (postgres.AccessPage, error) {
	if f.accessErr != nil {
		return postgres.AccessPage{}, f.accessErr
	}

	rec, ok := f.owners[namespace]
	if !ok || rec[0] != tenantID || f.trashed(namespace) {
		return postgres.AccessPage{Facts: []postgres.AccessFact{}}, nil
	}

	byName := map[string]string{}
	var names []string
	for id, m := range f.memberships {
		if m.TenantID == tenantID && m.RetiredAt == nil && m.Username > after && (username == "" || m.Username == username) && f.reaches(ctx, id, namespace) {
			byName[m.Username] = id
			names = append(names, m.Username)
		}
	}

	sort.Strings(names)
	names, next := fakePage(names, limit)
	facts := make([]postgres.AccessFact, 0, len(names))
	for _, name := range names {
		facts = append(facts, f.accessFact(ctx, byName[name], namespace))
	}

	return postgres.AccessPage{Facts: facts, Next: next}, nil
}

// fakePage cuts a sorted list as the store does: the cursor is the last
// key of a full page that has more after it.
func fakePage(keys []string, limit int) ([]string, string) {
	if limit <= 0 || limit > postgres.AccessPageMax {
		limit = postgres.AccessPageMax
	}

	if len(keys) <= limit {
		return keys, ""
	}

	return keys[:limit], keys[limit-1]
}

func (f *fakeIdentity) trashed(ns string) bool {
	return f.trash != nil && f.trash.isDeleted(ns)
}

// reaches is the store's seatReach and namespaceReach.
func (f *fakeIdentity) reaches(ctx context.Context, membershipID, ns string) bool {
	fact := f.accessFact(ctx, membershipID, ns)
	if fact.IsAdmin || (fact.Owner != nil && *fact.Owner == membershipID) {
		return true
	}

	if fact.Owner == nil && !fact.CreatedByApp {
		return true
	}

	if fact.Owner != nil && fact.OwnerSponsor == membershipID && (fact.OwnerSponsorAccess == "read" || fact.OwnerSponsorAccess == "own") {
		return true
	}

	return fact.Effective.HasAccess()
}

func (f *fakeIdentity) accessFact(ctx context.Context, membershipID, ns string) postgres.AccessFact {
	m := f.memberships[membershipID]
	rec := f.owners[ns]
	fact := postgres.AccessFact{
		MembershipID: membershipID, Username: m.Username, MemberKind: m.Kind, IsAdmin: m.IsAdmin,
		Namespace: ns, DisplayName: f.names[ns],
		Rules:     f.scopes.rulesOf(ns),
		Effective: f.effective(membershipID, ns),
	}

	_, fact.CreatedByApp = f.createdBy[ns]
	if rec[1] != "" {
		owner := rec[1]
		fact.Owner = &owner
		fact.OwnerUsername = f.memberships[owner].Username
		fact.OwnerSponsor, fact.OwnerSponsorAccess, _ = f.SponsorOf(ctx, owner)
	}

	if access, ok := f.grants[membershipID+"|"+ns]; ok {
		fact.Direct = &postgres.AccessDirect{Access: access, Kinds: f.kindsOfGrant(membershipID + "|" + ns)}
	}

	teams := f.liveTeamGrants(membershipID, ns)
	sort.Slice(teams, func(i, j int) bool { return teams[i].Name < teams[j].Name })
	for _, t := range teams {
		fact.Teams = append(fact.Teams, postgres.AccessTeam{Team: t.Name, Access: t.Access, Kinds: t.Kinds})
	}

	return fact
}
