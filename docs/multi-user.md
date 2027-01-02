# User accounts and the organization view

Status: **built** (all but [Later](#later)). First written as a proposal on
2026-12-15, brought up to date with `main` and implemented on 2026-12-28.

## What it does

- **Several users** on one server, each with their own login, devices,
  forge accounts, API tokens and notifications.
- **Users page** (`/admin`) where admins create users, reset passwords,
  disable and delete people, change roles and move or revoke devices.
- **A personal view and an organization view**, switched by "Show people in
  org" at the top: only your own work, or also the organization's repos and
  what other people share.
- **Personal and organization repos**: a repo is known only to those who have
  it until an admin makes it the organization's.
- **Requests**: a member can ask for a repo they have to become the
  organization's; an admin approves or declines it on `/admin`.
- **People**, on a repo's page: everyone who works on it, on which device
  and branch, where each branch left the default branch, and its state.

A server with one user works as before, with a username on the login form.
It can be [anything you like](#usernames).

Not goals: several organizations on one server, SSO/OIDC, email. The server
runs on a NAS with no mail setup, so nothing depends on sending mail.

## One server is one organization

There is no `orgs` table: everyone with an account belongs to the same
organization, and a second organization runs a second server. If that ever
changes, an `org_id` on `users` and `repos` is the place to start.

**Repos are shared.** A repo is an identity (remote URL, root commit), not
something a person owns, which is what lets two people's copies of one
project meet on one page. Ownership is recorded on devices, forge accounts,
tokens, sessions, enrollment codes and attention items (`user_id`); a
checkout belongs to its device's user.

## Roles

| Role | Can |
| --- | --- |
| `admin` | Everything a member can, plus: every user's devices, copies and forge accounts; the Users page; server settings; org-wide forge accounts; forge host aliases (they change how everyone's remotes are matched); `/api/v1/export*` and `/api/v1/logs`. |
| `member` | Their own devices, copies, forge accounts, API tokens and notifications, and People on repos they can see. |

In the code a page or action checks a **permission**, never a role:
`internal/server/permissions.go` lists them (`everyone`, `repos`, `forges`,
`users`, `server`) and which role has which. Another role would be one more
line there and in the `users.role` check. `/admin` shows the same table under
"What each role can do". There can be any number of admins.

At least one enabled admin who has a password must exist: demoting, disabling
or deleting the last one is refused. Admins can't do those things to
themselves, or reset their own password from the Users page.

## What a member sees

A repo is visible to a member when it is an [organization repo](#personal-and-organization-repos),
when one of their devices has or had a copy of it, or when one of their forge
accounts, or an org-wide one, lists it.
Anything else answers 404, not 403, so names don't leak.

| Thing on a visible repo | Member sees |
| --- | --- |
| Their own copies, devices, branches, history | everything |
| Other people's copies | on the dashboard, in People, the commit graph and Agent work, if their copies of that repo are [shared](#personal-and-organization-repos) and the device isn't private |
| Other people's paths, file names, commit messages | never |
| Data from other people's forge accounts (tips, history, pull requests, issues) | never; only their own and org-wide accounts |
| Attention items about the repo (remotes diverged, CI failing) | yes; these can name the project's remotes |
| Attention items about other people's copies or devices | no |
| Rename, archive, dismiss a repo's items | only a personal repo nobody else has; otherwise admins, since it changes what everyone sees |

A personal repo only one person has stays invisible to everyone but admins. Admins see
everything everyone's devices report; the Account page says so.

### The checkbox

"Show people in org" is on every page once there is a second user, off at
first, and remembered per user (`users.org_view`).

| | Off: personal | On: organization |
| --- | --- | --- |
| Commit graph | your copies | also others' shared copies: branches, agents and states, without commit messages |
| Agent work | your agents | everyone's who shares, with a commit graph for each repo that has an agent active in the last 2 hours |
| Pull requests | in your repos (yours, or your own forge accounts list them), and any you wrote or are asked to review | also those org-wide forge accounts list |
| Issues | the same, with assigned instead of asked to review | also those org-wide forge accounts list |
| Dashboard | repos you have, or your own forge accounts list; your copies | also organization repos, those of org-wide forge accounts, and others' shared copies as `user/device`; each repo counts your computers and other people's ("organization computers") apart |
| Repo page | your copies | also People |
| Devices, attention, forges | yours | the same for members; everyone's for admins |

It is a view, not a permission: a link to an organization repo works either
way, and it doesn't touch the Users page, the API, tokens or notifications. An
organization repo you have no copy of never raises attention items or
notifications for you.

### How it is enforced

`requireLogin` and `requireRead` put the user in the request context. The
functions that read devices, checkouts, forge accounts and attention items
call `scope(ctx, …)`, which limits the query to that user, so a new page
built from them is limited too. Background jobs have no user in their
context and see everything; a request that starts shared work (a forge sync)
uses `asSystem(ctx)`.

`TestMembersSeeOnlyTheirOwn` opens every GET route in `server.go` as two
members, with a session and with a token, and fails if anything of the
other's appears outside the places for shared copies: People, the commit graph,
and rows on the dashboard and Agent work. Those are checked for what must not be
in them. `TestMembersChangeOnlyTheirOwn` posts other
people's ids to every POST route. Both read the routes from the source, so
new ones are covered.

### Limits of this

- **Copies are matched by what agents report.** Someone who sets a remote URL
  or fabricates history to match a project will appear on it, and see its
  People section. Accounts are for people who are trusted to work together,
  not for strangers.
- **Members can make the server fetch URLs**, by adding a forge account. The
  requests come from the server's network.

## People

Shown on `/repos/<name>` in the organization view, when the viewer may see
someone else's copies. A row per copy: device, branch, **based on**, status and last activity.
Status has what the owner's own card says about the copy: uncommitted (staged,
modified, untracked, and for how long), conflicts, a merge or rebase in
progress, unpushed, to pull, upstream gone, other branches with unpushed
commits, stashes, a missing worktree directory, offline, and that the agent
couldn't read it (without git's message, which can hold a path). Left out are
the owner's other remotes and forges. Filters:
everyone, with unfinished work, active this week. **Branches in play** lists
each branch that is checked out or not fully pushed, with who has it, and
marks those that different people have at different commits.

**Based on** comes from `proto.Branch.Base`: the merge-base with origin's
default branch and how many commits each side has since. The agent works it
out with two git calls per branch, again only when the branch or the default
branch moves. Agents from before this don't send it and the column shows
"–". It is as of the device's last fetch; when a forge the viewer can see has
a newer default branch, the row says "older main".

## Pull requests

The repos list names the ones you wrote or are asked to review under their repo.
`/pulls` lists all the open ones the viewer's forge accounts, or the org-wide ones,
can see: waiting for your review, yours, and others, each with the computers
that have its branch checked out. "You" are the usernames of your own forge
accounts, so someone without one has no first two groups. For members to
see the pull requests of organization repos, they connect their own account
or an admin adds one **for everyone**. Requests to a team are shown but don't
count as yours: the tracker doesn't know who is in it.

## Issues

`/issues` lists the open ones, read like pull requests and shown to the same
people: assigned to you, opened by you, and others, with a filter by repo or
text. The repos list and a repo's page say how many it has. Nothing is written
to a forge: a title opens the issue there. A token from before this
needs *Issues* (GitHub fine-grained) or *issue* (Gitea/Forgejo) read access
added; until then the page names the hosts it can't read.

## Personal and organization repos

Each repo is one or the other (`repos.org`), set by admins:

| | Personal (at first) | Organization |
| --- | --- | --- |
| Who can open it | people who have it | every member |
| People's copies of it | not shared | shared |
| Rename, archive | its owner while nobody else has it, admins | admins |

Each person can choose otherwise for **their own copies** of a repo
(`repo_sharing`): keep them out of an organization repo, or share them on a
personal one, which shows them only to others who have it too. A device marked
**private** on `/devices` is never shown, whatever the repo says.

Not sharing only hides your copies: you still see those of people who do.
Admins see all copies, tagged "not shared" or "private device" when others
don't.

**Asking.** A member who has a personal repo can ask, on its page, for it to
become the organization's (`repo_requests`), with a note. Admins see a count by
**Users** in the menu and answer on `/admin`, where it says who else has copies,
since approving shares those too. Admins with ntfy set up are told. The
member sees the answer on the repo's page and can ask again.

Both are set in the People section of the repo's page, or for all repos at
once on `/sharing`. Admins' changes go in the audit log. When two repos turn
out to be one and are merged, the result is the organization's if either was,
and anyone whose copies weren't shared before keeps them unshared. A copy that
moves to another project (its remote is changed) follows that project.

## Passwords and sessions

- **argon2id**, 19 MiB, 2 passes, 1 lane (OWASP's low-memory setting), one at
  a time. The first draft had 64 MiB, which is half the container's 128 MB
  cap. Stored as a PHC string, so parameters can change later.
- **At least 12 characters, 16 for admins**; not containing the username, and
  not among the NCSC's 100,000 most used passwords
  (`common-passwords.txt` has those of 12 or more characters). The first
  admin's password from the environment is taken as it is.
- **Throttling:** after 4 wrong passwords for one username from one address,
  or 30 from one address, each further one doubles the wait, up to 5 minutes.
  Not per username alone, which would let anyone lock the admin out. Behind
  Tailscale Funnel or a reverse proxy the address is the visitor's own, from
  `X-Forwarded-For`, which only a [trusted proxy](synology.md#optional-settings-via-environment)
  is believed about. An IPv6 /64 counts as one address. In memory only.
- Changing or resetting a password, a role change and disabling sign the user
  out everywhere. Disabling also blocks their devices and API tokens.
- **Destructive admin actions** ask for the admin's password again 15 minutes
  after it was last entered.
- **Setup links** (72 h) and **reset links** (24 h): 32 random bytes, stored
  hashed, shown once, single use, replaced when another is made. Opening one
  doesn't use it up, since chat apps fetch links to preview them. They are
  kept out of the logs.

### Two-factor sign-in

Each user can turn it on under **Account → Two-factor sign-in**: scan a QR code
with any authenticator app (TOTP, RFC 6238), and enter one code to confirm. From
then on a sign-in takes the password and a code. Admins can make it
**required for everyone** in Settings (or `STRAY_REQUIRE_TWO_FACTOR=1`): whoever
doesn't have it, signed in or not, can open only the page to set it up.

- **Ten recovery codes**, shown once when it is turned on, each work once in
  place of a code.
- **Lost both?** An admin resets it on the Users page, or from the command line
  (below). A password reset link doesn't: it still asks for the code.
- Each code works once, and after 4 wrong ones each further one doubles the wait,
  up to 5 minutes. That limit is per user, not per address: only someone who has
  the password gets to try.
- Turning it on signs out the user's other browsers. Turning it off, or making
  new recovery codes, takes the password.
- The secret is encrypted with the server's `secret.key`, like forge tokens;
  recovery codes are stored hashed. Neither is in the sanitized export. If that
  key is lost, recovery codes still work.
- **Devices and API tokens don't use it**: they have their own secrets, made
  while signed in.

### Usernames

What you sign in with; everything else refers to users by id, so a rename
breaks nothing: sessions, devices and tokens keep working. Admins change their
own on `/account` (with their password) and others' on the Users page. Members
can't. The audit log keeps the old name. As in Gitea, the first admin can be
named at setup: `STRAY_ADMIN_USER`, read together with `STRAY_ADMIN_PASSWORD`.

The sign-in form comes filled in only while the sole account is still called
`admin`: a chosen name isn't shown to someone who isn't signed in.

### First start, and being locked out

Migration `0012` creates user 1, `admin`, and gives it everything that
exists. If it has no password, the server sets `STRAY_ADMIN_PASSWORD` (or the
generated `data/admin-password`), and the name `STRAY_ADMIN_USER` if given.
**After that both are ignored**, so
an old value can't undo a password change.

```sh
docker exec <container> /strayd admin list-users
docker exec <container> /strayd admin reset-password <username>   # prints a one-time link
docker exec <container> /strayd admin reset-two-factor <username> # lost authenticator app
```

## Notifications, forges, tokens

- **ntfy** settings are per user, on `/account`. A user gets items about
  their own copies and devices, and about repos in their space. Admins can
  opt in to everyone's. `STRAY_NTFY_URL` and `STRAY_NOTIFY_MIN` set the first
  admin's.
- **Forge accounts** belong to whoever adds them. An admin can add one **for
  everyone**: every user then sees every repo it lists, private ones
  included.
- Each device is told only its own user's forge namespaces (and org-wide
  ones), which decide which submodules it tracks.
- **API tokens** see what their owner sees, and never the Users page.
- **Webhooks and CI** (`/hooks/*`, `/v1/ci`) stay server-wide.

## Decisions

| Question | Decided |
| --- | --- |
| Whose repos | Personal at first; admins make them the organization's. Each person's choice about their own copies wins. Devices can be private |
| What people see first | Their own work, admins too; "Show people in org" widens it |
| Org-wide forge repos nobody has checked out | Members see them; that is what "for everyone" means |
| Moving a device to another user | Admins only |
| `STRAY_ADMIN_PASSWORD` | First start only |
| Renaming and archiving a shared repo | Admins only |

## Trying it on one machine

`scripts/multiuser-demo.sh` (needs Go, git, curl) starts a server with
throwaway data, users alice and bob, and a real agent for each, with a clone
of the same project. `DEMO_ONCE=1` only checks that it works and exits.

## Later

- Signing in by Tailscale identity.
