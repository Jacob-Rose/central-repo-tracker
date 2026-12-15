# Subscribing a repo from CI

Any repo can report its CI results to repo-tracker. This also makes the repo
appear on the dashboard even if it's not cloned on a tracked machine and not
on a connected forge account.

1. On the server: **Settings → Generate CI token**.
2. In the repo (GitHub or Gitea/Forgejo): add secrets `RT_SERVER` (your server URL)
   and `RT_TOKEN` (the token).
3. Add a final step to the job you care about:

```yaml
      - name: Report to repo-tracker
        if: always()
        uses: <owner>/repo-tracker@main   # Gitea: uses: https://your-gitea/<owner>/repo-tracker@main
        with:
          server: ${{ secrets.RT_SERVER }}
          token: ${{ secrets.RT_TOKEN }}
```

`if: always()` makes sure failures get reported too. The step never fails the
build unless you set `fail-on-error: "true"`.

Without the action, it's one request:

```sh
curl -H "Authorization: Bearer $RT_TOKEN" -H 'Content-Type: application/json' \
  -d '{"repository":"https://github.com/me/proj","branch":"main","sha":"abc123","workflow":"tests","status":"failure"}' \
  "$RT_SERVER/v1/ci"
```

A failing run on a repo's default branch shows up under **Attention**.

The server must be reachable from your CI runners. GitHub-hosted runners
can't reach a NAS on your LAN; use a self-hosted runner, a Gitea runner on
your network, or expose `/v1/ci` through a reverse proxy.
