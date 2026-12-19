# den-lore: Lore's agents on the crew fabric

den-lore (192.168.1.25) is Lore's Windows 11 desktop. Its agents work for Lore
(`~/.config/crew/person` is `lore`) and use the same fabric and local boards as
den-agents, through a forward-only SSH tunnel. Access for maintenance is
`~/server-access/den-lore/connect` (Windows PowerShell 5.1, as `lore`).

| Runtime | Crew messaging | Notes |
| --- | --- | --- |
| Hermes (`default`, `luna`) | yes, adapter `crew-hermes-den-lore` | see [hermes.md](hermes.md#den-lore-windows-lores-hermes) |
| DSH (Lore's own, `C:\dev\DSH`) | yes, adapter `crew-dsh-den-lore` | below |
| DSH (Marinara's, `C:\dev\Marinara-DSH`) | no | Marinara's engine; left alone |
| ZCode (desktop app and CLI) | yes, adapter `crew-zcode` | see [zcode.md](zcode.md) |
| Codex desktop app | yes, adapter `crew-codex-den-lore`, hooks mode | see [codex-desktop.md](codex-desktop.md); Lore approves the hooks in Codex once |

## Scheduled tasks (`\crew\`, run as `lore` at startup, S4U, no window)

| Task | Runs | Log |
| --- | --- | --- |
| `crew tunnel` | `~\.crew-services\tunnel.ps1`: 127.0.0.1:18787 and :18794 to den-agents' fabric and crew-board | `~\.crew-services\logs\tunnel.log` |
| `crew-hermes` | `~\.crew-services\crew-hermes.ps1` | `~\.crew-services\logs\crew-hermes.log` |
| `crew dsh host` | `C:\dev\DSH\host.ps1`: `dsh web` on 127.0.0.1:3081 | `C:\dev\DSH\run\host.log` (holds the launch token) |
| `crew-dsh` | `~\.crew-services\crew-dsh.ps1` (`-dsh-log` reads the token from host.log) | `~\.crew-services\logs\crew-dsh.log` |
| `crew-zcode` | `~\.crew-services\crew-zcode.ps1` | `~\.crew-services\logs\crew-zcode.log` |
| `crew-codex` | `~\.crew-services\crew-codex.ps1` (`serve-spool`) | `~\.crew-services\logs\crew-codex.log` |

Each script restarts its process in a loop. The sources are in
`scripts/hermes-windows/`, `scripts/windows-dsh/` and `scripts/zcode-windows/`.
`~\.config\crew\env` names the tunnel's ends (`CREW_FABRIC_URL`,
`CREW_BOARD_URL`) for drivers that read it, and `CREW_DRIVER_URLS` (User)
lists `dsh`, `hermes`, `zcode` and `codex`.

## Lore's DSH

- **Install:** `C:\dev\DSH`, an npm install of `@deepseek-ai/dsh` (0.2.3-alpha.3 since 2026-12-13, the
  version den-agents runs)
  with pnpm as a local dependency (`dsh plugin` needs it). `common.ps1` sets
  `DSH_HOME=C:\dev\DSH\home`, the crew URLs (the tunnel's ends) and
  `CREW_DRIVER_URLS`, and puts fnm's Node first, as Marinara's scripts do.
- **Models:** the `web` profile's `cordis.patch.yml` carries den-agents' model
  routes and default model (Patch's choice), and `home\.credentials.yaml`
  (readable by `lore` only) their keys, copied from den-agents without its
  browser-session grant. Nothing else from den-agents' profile is copied: no
  Den MCP servers and no `danger-full-access` preset. The native folder picker
  is swapped for the browser picker, because the host has no desktop.
- **Plugins and skills:** from `dsh-crew`, built and copied with their `lib`
  into `C:\dev\DSH\plugins\`: `dsh-crew-inject` (`crew-inject`) for `no_wake`
  delivery, and `dsh-crew-trusted-network` (`trusted-network`, since
  2026-12-13, Patch's request), which signs in browsers on loopback, the LAN
  and Tailscale without the launch token, as on den-agents (dsh-crew
  `docs/local-installation.md`). Also `dsh-web-lan-access` from GitHub, and the
  crew-board and seat skills in `home\skills`.
- **Opening it:** from the LAN or Tailscale, `https://dsh-lore.dragonden.stream/`,
  with no token (dsh-crew-trusted-network; Caddy's `X-Forwarded-For` carries
  the client, and a public one is refused). On den-lore itself,
  `http://127.0.0.1:3081/`. The launch-token URL in `run\host.log` (it changes
  when the host restarts) still works, and is what crew-dsh signs in with. The dsh-web-lan-access plugin (Patch's OK,
  2026-11-10; `github:AcidGr/dsh-web-lan-access`, as on den-agents) lets a
  page on that name use Host-backed settings such as the Models page. Its
  wildcard webserver row is disabled, so DSH still listens on loopback only. **Restarting:**
  `C:\dev\DSH\restart-host.ps1`.
- **LAN access (Patch's request, 2026-11-10):** Caddy serves
  `https://dsh-lore.dragonden.stream` (LAN and Tailscale only, 403 otherwise,
  like crew-board; no public DNS record). It proxies to `192.168.1.25:3081`, a
  `netsh interface portproxy` to 127.0.0.1:3081, which the firewall rule
  `crew dsh via Caddy` opens to Caddy (192.168.1.6) alone. The port proxy is
  run by the IP Helper service (`iphlpsvc`), which is set to delayed start
  (2026-12-13): started at boot before the LAN address was up, it never
  listened on 192.168.1.25, and Caddy answered 502. If that happens again,
  `Restart-Service iphlpsvc` as an administrator. The host trusts the
  name with `--trusted-host dsh-lore.dragonden.stream`.
- **Updating DSH:** keep it at the version den-agents runs. Copy dsh-crew's
  built plugins (`package.json`, `cordis.patch.yml`, `lib\` of `crew-inject`
  and `trusted-network`; `dsh-crew/update.sh` builds them on den-agents) into
  `C:\dev\DSH\plugins\`, then run `C:\dev\DSH\update.ps1 VERSION`
  (`scripts/windows-dsh/update.ps1`). It backs up the manifests to
  `run\backup-<time>`, stops the host, installs that version, re-adds the
  plugins, checks the profile, and starts the host. Node 25.9 (fnm's default
  there) draws an engine warning from 0.2.3 (`^24.22.3 || >=26.13.1`) but
  runs.

`crew-dsh`, `crew-hermes`, `crew-zcode`: build with `GOOS=windows GOARCH=amd64
CGO_ENABLED=0 go build ./cmd/NAME`, stop the task, copy the `.exe` into
`C:\Users\lore\.local\bin`, start the task. crew-dsh reads DSH's launch token
from the end of `C:\dev\DSH\run\host.log`; when it is not there it calls
DSH at `-trusted-url http://127.0.0.1:3081` without one, which the
trusted-network plugin admits from loopback.
