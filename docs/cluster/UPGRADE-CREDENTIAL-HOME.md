# Upgrade: a credential signs in to one tenant

*Status: written 2026-12-20 for the first release after v0.7.5.*

From this release a password, an API key or a public key signs in only to the tenant where it was made ([PERMISSIONS.md §1b](PERMISSIONS.md#1b-a-credential-acts-in-the-tenant-where-it-was-made)). A person or an agent with seats in two tenants needs a credential from each. This page is for the operator. It says how to find who needs a new way in before the upgrade, and how to give it.

## Who is affected

| Who | After the upgrade |
|---|---|
| a person or agent with one seat since the start | no change |
| a person with two seats who signs in through an identity provider | no change for that sign-in |
| a person with two seats and a password from before this release | **the password signs in nowhere.** The data does not say in which tenant it was set |
| an agent or service with two seats and a key | the key signs in to the tenant where it was made. When the data does not say where, it signs in nowhere |
| a person or agent with one seat that came later than the account itself | a password from before this release, and a key with no recorded tenant, sign in nowhere |
| a member of the operator's staff with a seat in `_cluster` and in a tenant | as in the rows above. `_cluster` is a tenant for this rule |

A seat that was removed but is still on record (a retired seat) counts as a seat.

## Steps

You need `psql`, the database URL of the directory, and the cluster token.

**1. Count.** The check reads only. It runs in a read-only transaction, and it prints no password, key or hash.

```sh
psql "$DATABASE_URL" -f docs/cluster/credential-home-check.sql
```

It prints one line for each finding, also when the count is 0. `used_last_30_days` says how many of these people and agents used such a sign-in lately.

| Finding | Meaning | What to do |
|---|---|---|
| 1 | a person or agent whose sign-in to a tenant stops | tell them (step 3) |
| 2 | the part of 1 with no other way in to that tenant | give a new credential (step 5) |
| 3 | a tenant whose last administrator has no sign-in left | do these first (step 6) |
| 4 | a tenant whose last administrator has only the identity provider left | test that sign-in before the upgrade; the database does not say if the provider still works |
| 5 | operator staff: a seat in `_cluster` and a seat in a tenant | step 7 |

**2. Get the names.** Keep this list private.

```sh
psql "$DATABASE_URL" -v names=1 -f docs/cluster/credential-home-check.sql
```

Each line gives the tenant, the username, the credential, where it signs in after the upgrade, and what way in to that tenant is left. If all counts are 0, upgrade and stop here.

**3. Tell the people** on lines 1, 3 and 5: which tenant, when the upgrade is, and how they get the new credential.

**4. Upgrade the directory. Stop every old directory pod before the first new one starts.** The directory is then away for a short time. No SQL is needed.

Do this also when you know that no operator changes a member at that time. A tenant administrator can add a member at any time. An old pod does not record where that person's password was made, so the password can stop after the upgrade. Step 8 finds it.

If you cannot stop the old pods first, know this about the time when pods of both releases run:

- the rule does not hold yet: an old pod signs in with the earlier rule. It holds 15 minutes after the last old pod stopped, when the last token that it gave has ended;
- do not add, remove or seat members, and do not set passwords. An old pod does not record the tenant.

**5. Set the new credentials, after the last old directory pod stopped.** The cluster token works for any tenant, also when nobody can sign in to it.

```sh
export DIRECTORY=https://directory.example.com   # your directory

# A password. It signs in to this tenant, and stops in every other one.
curl -fsS -X POST "$DIRECTORY/api/v1/tenant/members/<username>/password?tenant=<tenant>" \
  -H "X-Cluster-Token: $CLUSTER_TOKEN" -H 'Content-Type: application/json' \
  --data '{"password":"<new password>"}'

# An enrollment token for the second tenant. It works one time. The person or
# agent registers a key of its own with it.
curl -fsS -X POST "$DIRECTORY/api/v1/tenant/enroll-tokens?tenant=<second tenant>" \
  -H "X-Cluster-Token: $CLUSTER_TOKEN" -H 'Content-Type: application/json' \
  --data '{"username":"<username>"}'
```

An identity has one password. For two tenants, set the password in the one where the person uses the console, and use a key or the identity provider in the other. Two passwords need two identities.

An identity that has only identity provider sign-ins cannot get a password. Correct its provider sign-in, or seat a second identity.

**6. The last administrator of a tenant.** Set the password as in step 5, with their own tenant in `?tenant=`. Then they sign in and manage the tenant as before. If that person is no longer there, seat a new administrator:

```sh
curl -fsS -X POST "$DIRECTORY/api/v1/tenant/members?tenant=<tenant>" \
  -H "X-Cluster-Token: $CLUSTER_TOKEN" -H 'Content-Type: application/json' \
  --data '{"username":"<new username>","password":"<password>","is_admin":true}'
```

Give a password only for a new username. For a username that exists the answer is `409` with the code `existing_identity_password`, and nothing changes. Send it again with no password, then set the password as in step 5.

**7. Operator staff.** The cluster token itself does not change, so the operator is never locked out. For a person with a seat in `_cluster` and a seat in a tenant, set the password with `?tenant=_cluster`, and make a key or an enrollment token with `?tenant=<tenant>`.

**8. Run the check again at once after the upgrade, and do finding 3 first.** It also shows what changed after step 1. Findings 2, 3 and 4 say who still needs a way in. Finding 1 can stay above 0: a key that signs in to one of two tenants is still listed for the other.

## Roll back

Start the earlier image. No SQL is needed, and the new column can stay. Then:

- the earlier rule is back for every credential, the new ones included;
- the passwords and keys from step 5 work;
- a credential with no known tenant that was deleted because its member was removed does not come back;
- when a member is removed from a tenant, the earlier release also deletes the password that this release recorded there. If the person has a seat in another tenant, set the password again.

When you upgrade again, start at step 1: a password that the earlier release set or replaced does not record its tenant.

## Limits

- **A seat that an earlier release deleted leaves no row.** Neither the directory nor the check can then see that the identity had a second seat. A password or key with no recorded tenant counts as made in the seat that is left, if that seat was made together with the identity. If you know of an identity that had a seat in another tenant before, set a new password for it in step 5, and make its keys again.
- The check does not test an identity provider. Finding 4 needs a real sign-in.
