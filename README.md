# zs-proxy

A drop-in, private, OpenAI-compatible inference proxy.

This repository holds the `zs-proxy` source and its signed release binaries. The
binaries on the [Releases](https://github.com/txnlab/zs-proxy/releases) page are
the canonical downloads for the installer script, Homebrew, and Scoop. To build
from source, see [Building from source](#building-from-source).

📖 **Full documentation: [docs.zerosignal.ai](https://docs.zerosignal.ai/using-the-proxy/overview)** —
this README is a condensed version of those pages.

## Get started

1. **Create and fund your account at [zerosignal.ai](https://zerosignal.ai).** Create a
   passkey, then add funds with a card, Apple Pay, Google Pay, or crypto. Already have a
   funded chat-app account? Skip this step.

2. **Install.** On macOS:
   ```sh
   brew install txnlab/tap/zs-proxy
   ```
   On Linux, or macOS without Homebrew:
   ```sh
   curl -fsSL https://zerosignal.ai/install.sh | sh
   ```
   If the installer says its directory isn't on your `PATH`, add the line it prints.
   Windows uses Scoop; see [Install](#install).

3. **Sign in:**
   ```sh
   zs-proxy wallet login
   ```
   Your browser opens zerosignal.ai. Note the address under **This account**, then
   approve with your passkey. Back in the terminal, answer `y` if it shows the same
   address. The
   proxy now uses the same account and balance as the chat app. Your recovery phrase goes
   straight from the browser to the CLI on your computer, never through a server.

4. **Start the proxy:**
   ```sh
   zs-proxy proxy start
   ```
   It runs in the background at `http://localhost:9376/v1`.

5. **Connect your tools:**
   ```sh
   zs-proxy connect
   ```
   This finds the AI tools you have installed and points them at the proxy. For any
   other OpenAI-compatible tool, use base URL `http://localhost:9376/v1` and any API key
   (the proxy ignores it).

6. **Check it:** `zs-proxy status` shows the account, its balance, and whether it's
   ready to pay for requests.

Setting up over SSH, on a server, or with a separate wallet for an agent? See
[Advanced: other wallet setups](#advanced-other-wallet-setups).

→ [Quick start](https://docs.zerosignal.ai/using-the-proxy/quick-start)

## How it works

`zs-proxy` is a small **localhost daemon** that serves exactly one user — you —
backed by your [ZeroSignal](https://zerosignal.ai) account. Local clients (opencode,
LM Studio, the OpenAI SDKs, coding agents, …) point at it as if it were OpenAI; every
request is sealed and routed privately to a remote node, and the response is decrypted
before it comes back. Clients can't tell they aren't talking to OpenAI.

The `Authorization` header / API key is **always ignored** — admission is via your
on-chain account, not a static key. So any non-empty API key works in your client.

→ [What is the proxy](https://docs.zerosignal.ai/using-the-proxy/overview) ·
[Privacy & security](https://docs.zerosignal.ai/for-users/privacy) ·
[Pricing](https://docs.zerosignal.ai/for-users/pricing)

## Install

### macOS / Linux (one-line installer)

```sh
curl -fsSL https://zerosignal.ai/install.sh | sh
```

Downloads the right archive for your platform, verifies it against `checksums.txt`, and
installs `zs-proxy` on your `PATH`. Pin a version with `ZS_VERSION=1.2.3` or change the
target directory with `ZS_INSTALL_DIR`.

### macOS (Homebrew)

```sh
brew install txnlab/tap/zs-proxy
```

The macOS build is a code-signed, notarized universal binary. This is a Homebrew
**cask**, so `brew services` does not apply — auto-start is handled by
`zs-proxy proxy install-service` (see [Run as a service](#run-as-a-service)).

### Windows (Scoop)

Install [Scoop](https://scoop.sh) first, then:

```powershell
scoop bucket add txnlab https://github.com/txnlab/scoop-bucket
scoop install zs-proxy
```

### Direct download

Grab the archive for your platform from the
[latest release](https://github.com/txnlab/zs-proxy/releases/latest):

| Platform | Asset |
|---|---|
| macOS (universal) | `zs-proxy_<version>_darwin_all.tar.gz` |
| Linux | `zs-proxy_<version>_linux_<arch>.tar.gz` |
| Windows | `zs-proxy_<version>_windows_<arch>.zip` |

Verify against `checksums.txt`, extract, and put `zs-proxy` on your `PATH`.

### Docker

A container is the way to run the payer beside an agent that is also in Docker, or on a host
you don't install onto. Every release publishes a `linux/amd64` + `linux/arm64` image to
`ghcr.io/txnlab/zs-proxy`, tagged with the release (`vX.Y.Z`) and `latest`.

Set up the wallet in a volume once, then run the proxy. The passphrase that encrypts the wallet
comes from your shell, so set it first. `read -s` keeps it out of your shell history:

```sh
read -rs ZEROSIGNAL_KEYSTORE_PASSPHRASE && export ZEROSIGNAL_KEYSTORE_PASSPHRASE
docker run --rm -it -v zs-data:/data -e ZEROSIGNAL_KEYSTORE_PASSPHRASE \
  ghcr.io/txnlab/zs-proxy wallet import          # paste the 24- or 25-word phrase
docker run -d --name zs-proxy --restart unless-stopped --stop-timeout 60 \
  -p 127.0.0.1:9376:9376 -v zs-data:/data \
  -e ZEROSIGNAL_KEYSTORE_PASSPHRASE -e PROXY_SPEND_DAILY_CAP_USDC=10 \
  ghcr.io/txnlab/zs-proxy
```

(`-e ZEROSIGNAL_KEYSTORE_PASSPHRASE` with no value copies the variable from your shell, so the
passphrase never lands in the command line. If the variable isn't set, nothing is passed:
`wallet import` still prompts, but the detached proxy has no terminal to prompt on and can't open
the wallet. To pipe the recovery phrase in instead of pasting it, use `-i` and
`wallet import --stdin`.)

[`docker-compose.example.yaml`](./docker-compose.example.yaml) is the same stack as a compose
file. Five things worth knowing before you run it:

- **`/data` is the whole of the proxy's state** — it is `ZEROSIGNAL_HOME`: wallet, spend tally
  and its locks, ticket journal, operator catalog, TEE collateral cache, and a `config.yaml` if
  you drop one there. Mount it as a volume, or the wallet is gone at the next `docker run`.
  One container per volume: the spend guard and ticket journal take a file lock. The one config
  key the image overrides is `server.listen`: it sets `PROXY_SERVER_LISTEN=0.0.0.0:9376`, and
  `PROXY_*` variables are applied after the file, so change the bind address with the variable.
- **Publish to the host's loopback**, as above. The listener inside the container is
  `0.0.0.0:9376`, and the HTTP surface has **no authentication** — any API key is accepted —
  while the process signs escrow with the wallet's USDC. Anything that can reach the port can
  spend that balance. That includes every container on the same Docker network, which is how
  an agent beside it is meant to call it (`http://zs-proxy:9376/v1`): put only containers you
  would hand the wallet to on that network. On Linux, a port published without `127.0.0.1:`
  is open to the network whatever ufw or firewalld say, since Docker writes its own rules.
- **Set a daily spend cap.** The proxy's default is no cap. `PROXY_SPEND_DAILY_CAP_USDC` bounds
  what it spends in a UTC day, whoever is calling; the commands above and the compose example
  set 10 USDC. Environment outranks a `config.yaml` in the volume, so change the cap in the `-e`
  flag or the compose file, not in the config. A one-off command such as `status` reads the cap
  from its own environment, so give it the same `-e` to see the cap the server enforces.
- **`docker stop` is the graceful drain.** The binary is PID 1 and takes SIGTERM, so no init is
  needed. The write timeout is deliberately 0, so a generation can still be streaming when the
  drain starts; give a stop longer than the 10s default (`stop_grace_period`, or `docker stop -t
  60`) instead of letting it escalate to SIGKILL.
- **The wallet is the encrypted file backend**, because a container has no OS keychain. That is
  what `ZEROSIGNAL_KEYSTORE_PASSPHRASE` unlocks, on every command — without it, an interactive
  run (`docker run -it`) prompts. An env mnemonic also works and keeps no wallet in the volume.

Every wallet and ticket command runs in the same image against the same volume, e.g.
`docker run --rm -v zs-data:/data -e ZEROSIGNAL_KEYSTORE_PASSPHRASE ghcr.io/txnlab/zs-proxy tickets`.

Each published image carries a signed build provenance record naming the commit and the
workflow that built it. Check one before you run it; pin the workflow and the tag, or any
workflow in the repository passes. It prints nothing and exits 0 when the image checks out:

```sh
gh attestation verify oci://ghcr.io/txnlab/zs-proxy:vX.Y.Z \
  --repo TxnLab/zs-proxy --deny-self-hosted-runners \
  --signer-workflow TxnLab/zs-proxy/.github/workflows/release-docker.yml \
  --source-ref refs/tags/vX.Y.Z
```

Write the owner as `TxnLab`: `--signer-workflow` is matched case-sensitively against the
signing certificate, which records the organization's own spelling.

To build the image yourself instead, from a checkout: `make docker IMAGE=zs-proxy:local` (or
`docker build -t zs-proxy:local .`), then use `zs-proxy:local` in place of the published name.

## Run the proxy

`proxy start` backgrounds a self-managed daemon and returns you to the shell with the
endpoint live on `127.0.0.1:9376`:

```sh
zs-proxy proxy start              # start in the background
zs-proxy proxy start --foreground # serve in this process (supervisors / debugging)
zs-proxy proxy stop               # graceful drain of in-flight streams
zs-proxy proxy status             # pid, uptime, listen address, network
zs-proxy proxy restart            # restart the daemon
zs-proxy proxy logs -f            # follow the daemon log (metadata only — never prompts or responses)
```

`proxy start` accepts `--port` and `--config`. The background daemon does
**not** survive a reboot and isn't restarted on a crash — for that, install it as a service.

## Run as a service

To start at login/boot and restart on failure, register an OS service:

```sh
zs-proxy proxy install-service                     # register + enable (current config)
zs-proxy proxy install-service --port 9376         # pin a --config / --port
zs-proxy proxy install-service --print             # print the unit / command instead of installing
zs-proxy proxy uninstall-service                   # stop + remove
```

The binary registers itself — a **launchd LaunchAgent** (macOS), a **systemd user unit**
(Linux), or a **Windows service via the SCM** — running `proxy start --foreground` with its
resolved path and your flags baked in. Installs are **per-user** so the service can reach
your keychain wallet. On Windows this needs administrator rights (it raises a UAC prompt if
you aren't elevated) and runs as the installing user.

> **Set up the wallet first.** A service has no terminal to prompt on, so it refuses to
> run without a wallet, and `install-service` checks before installing anything. Run
> `zs-proxy wallet login` first. (An env mnemonic in your shell doesn't count: the service
> never sees your shell's environment.)

→ [Running as a service](https://docs.zerosignal.ai/using-the-proxy/running-as-a-service)

## Connect your tools

`zs-proxy connect` autoconfigures third-party AI tools to use the running proxy:

```sh
zs-proxy connect            # detect installed tools and configure them
zs-proxy connect opencode   # configure just one
zs-proxy connect --list     # show detected tools and the config paths they'd get
zs-proxy connect --print    # render the config without writing anything
```

Known integrations: `opencode`, `openclaw`, `pi`, `hermes`, `aider`, `continue`, `codex`,
and `generic`. Step-by-step guides — including GUI apps `connect` doesn't write for
(SillyTavern, Open WebUI, LibreChat, Chatbox, Cherry Studio) — are in the
[how-to guides](https://docs.zerosignal.ai/using-the-proxy/guides).

For anything else, configure it manually as an OpenAI-compatible endpoint:

- **Base URL:** `http://localhost:9376/v1`
- **API key:** anything — it's ignored

Quick sanity checks:

```sh
curl http://localhost:9376/healthz
curl http://localhost:9376/v1/models
```

Supported routes include `/v1/chat/completions`, `/v1/completions`, `/v1/responses`,
`/v1/models`, and `/v1/images/*`.

→ [Connecting AI tools](https://docs.zerosignal.ai/using-the-proxy/connecting-tools) ·
[MCP servers](https://docs.zerosignal.ai/using-the-proxy/mcp)

## Advanced: other wallet setups

[Get started](#get-started) signs the proxy in to your zerosignal.ai account, so both
share one balance. Other ways to set up the wallet:

```sh
zs-proxy wallet login --no-browser   # SSH / headless: print the sign-in URL instead of opening it
zs-proxy wallet import               # paste the 24-word phrase (web app → Settings → Recovery)
zs-proxy wallet import --stdin       # ...or pipe it in, for scripts
zs-proxy wallet new                  # a fresh, empty wallet that isn't your web account
zs-proxy fund --wait                 # fund that wallet: deposit address + QR, then wait for it
```

- **`--no-browser`:** the sign-in finishes on a temporary `127.0.0.1` listener on the
  machine running `zs-proxy`, at the `port=` in the printed URL, and waits 3 minutes. To
  finish it from a browser on another computer, open a second SSH session from that
  computer that forwards the port (`ssh -L <port>:127.0.0.1:<port> <host>`), then open the
  URL. If you can't forward a port, use `wallet import` instead.
- **One wallet per OS user.** To give an agent its own budget, let it pay from a
  [spending grant](#paying-from-a-spending-grant), or run it under a separate OS user or
  machine and use `wallet new` there.
- **Servers and CI:** set any `*_MNEMONIC` environment variable (a 24- or 25-word phrase),
  or `ZS_MNEMONIC_URLS` to load it from AWS, GCP, or Azure secret stores. `proxy start`
  then skips wallet setup entirely. An agent on a [spending grant](#paying-from-a-spending-grant)
  needs only `ZS_GRANT_TOKEN`. The `status`, `fund`, `slots`, and `doctor` commands
  read only the keychain wallet, so they don't work with an env mnemonic, except `status`
  and `doctor` on a spending grant. An installed
  service doesn't inherit your shell's environment either, so `install-service` refuses
  without a keychain wallet; use `install-service --print` and add the variable to the
  unit yourself.
- **Switching accounts:** `wallet login` / `import` / `new` refuse to replace an existing
  wallet unless you pass `--force`. A running proxy keeps paying from the old wallet until
  you run `zs-proxy proxy restart`.
- **No silent wallets:** with no wallet and no terminal to ask on (a service, a script,
  piped input), the proxy exits with an error instead of creating an empty wallet.

The wallet lives in your **OS keychain** (macOS Keychain / Windows Credential Manager /
Linux Secret Service) on signed releases. Inspect it with `zs-proxy wallet show`, or reveal
the phrase with `zs-proxy wallet export`.

→ [Other ways to set up your wallet](https://docs.zerosignal.ai/using-the-proxy/wallet-and-funding#other-ways-to-set-up-your-wallet) ·
[Funding](https://docs.zerosignal.ai/using-the-proxy/wallet-and-funding#funding) ·
[Recovery](https://docs.zerosignal.ai/for-users/recovery)

## Paying from a spending grant

A spending grant lets a CI job, a server or any other agent pay for requests with money that
isn't in its account. The grant's owner puts USDC in the grant and gives the agent a **grant
token**: one string that holds the network, the grant and a key made for that agent, with a
limit per ticket, per day and in total, and an expiry. The agent needs no wallet, no USDC, no
ALGO or SOL, and no `zs-proxy fund`. The owner can revoke the key at any time.

```sh
export ZS_GRANT_TOKEN="zsg1:…"   # from the grant's owner, kept in the CI's secrets
zs-proxy doctor                  # does the grant pay for this key?
zs-proxy proxy start
```

- **The token is a secret.** Whoever has it can spend from the grant within that key's limits.
  Give each agent its own, so its limits and its revocation are its own. The proxy reads it
  from the environment only, never from `config.yaml`.
- **A config that names something else is refused,** such as another network, grant or
  `proxy_payer_addr`. A wallet on the same machine isn't used or unlocked.
- **`status`** shows the grant's balance, the key's limits and what it has spent. `fund`,
  `slots`, `withdraw`, `close-deposit`, `wallet opt-in` and `grant` are for a wallet's own
  funds, and refuse while a grant is set. Run one with `ZS_GRANT_TOKEN=` to reach the wallet again,
  and with `PROXY_ZS_FEE_PAYER_ADDR=` too if you set one.
- **Disputes need a fee.** The grant pays for requests, but an agent that disputes a receipt,
  or refunds a stuck ticket itself, sends a transaction of its own. To allow that, load a second
  key that holds a little ALGO or SOL and name it in `PROXY_ZS_FEE_PAYER_ADDR`. Without one, the
  agent disputes nothing, and a stuck ticket waits for the node or the grant's owner to end it.
  Its money goes back to the grant either way.
- **An agent can make its own key instead,** so that no one else ever holds it. Set its phrase in
  any `*_MNEMONIC` variable and the grant in `PROXY_ZS_GRANT_ID` (a number on Algorand, an address
  on Solana), and send the owner the address `zs-proxy wallet address` prints, to add to the grant.

### Making a grant

You own the grants your wallet makes. Make one, then add a key to it for each agent:

```sh
zs-proxy grant create --usdc 20 --expires 30d        # prints the grant's id, such as 42
zs-proxy grant key add 42 --generate --daily-limit 2 # makes an agent's key and prints its grant token
zs-proxy grant key add 42 <address>                  # or adds a key the agent made itself
zs-proxy grant key list 42                           # its keys, their limits and what each has spent
zs-proxy grant show 42                               # the same, and what the grant holds
```

The grant token is shown once and stored nowhere, so put it in the CI's secrets right away, as
`ZS_GRANT_TOKEN`. A key with no limits can spend everything the
grant holds: `--ticket-limit`, `--daily-limit`, `--total-limit`, `--max-open` and `--expires` set
them, and `grant key update` changes them later. A key stops when the grant did at the time you
added it, so after you extend the grant, extend its keys too.

The grant also holds a small deposit of ALGO or SOL, which stores its open tickets (`--slots`, 10
by default) and comes back when it closes.

To stop an agent, `zs-proxy grant key revoke 42 <address>` cuts it off at once. To take everything
back:

```sh
zs-proxy grant revoke 42          # stops every key for good, returns the unspent USDC
zs-proxy grant recover 42 --all   # ends tickets an agent left open, once their deadlines pass
zs-proxy grant close 42           # deletes the grant and its keys, returns the rest
```

## Command reference

```sh
# lifecycle
zs-proxy proxy start | stop | status | restart        # manage the background daemon
zs-proxy proxy start --foreground                      # serve in the current process
zs-proxy proxy logs [-f] [-n <lines>]                  # tail the daemon log
zs-proxy proxy install-service | uninstall-service     # run at login/boot via the OS service manager

# wallet
zs-proxy wallet login                                  # browser passkey import (no paste)
zs-proxy wallet import | new | export                  # paste-import / generate / reveal phrase
zs-proxy wallet show | address                         # inspect the loaded wallet
zs-proxy wallet opt-in                                 # opt the account in to USDC

# funding + health
zs-proxy fund [--wait]                                 # deposit address + QR + on-ramp links
zs-proxy status                                        # wallet, balance, funding status
zs-proxy doctor                                        # end-to-end diagnostics

# tools
zs-proxy connect [tool]                                # autoconfigure AI tools to use the proxy

# concurrency + the prepaid ticket pool
zs-proxy slots [n]                                     # show or set how many tickets can be open at once
zs-proxy withdraw <amount-algo>                        # reclaim unreserved ALGO from the pool
zs-proxy close-deposit                                 # close the pool and refund the full balance

# tickets
zs-proxy tickets                                       # open escrow tickets and what can resolve them
zs-proxy tickets get <ticket-id> | recover [ticket-id] # inspect / resolve one ticket

# spending grants, for agents that pay from this wallet's USDC
zs-proxy grant create | list | show | fund | update    # make and manage grants
zs-proxy grant key add | list | update | revoke | delete  # the agent keys on a grant, and their limits
zs-proxy grant withdraw | revoke | recover | close     # take the money back

# inspection
zs-proxy config path | print-effective                 # resolved config path / merged config
zs-proxy version                                       # product + proto versions + network ids
zs-proxy --help                                        # full command tree
```

Flags are bound per command, not globally: `--config <path>` is accepted by most
commands, `--port` by the `proxy` lifecycle commands and `install-service`, and
`--foreground` only by `proxy start`.

→ [Proxy CLI reference](https://docs.zerosignal.ai/reference/cli-1) — every command and flag.

## Configuration

No `config.yaml` is required — `zs-proxy` ships with embedded per-network defaults and
boots on **mainnet** by default, listening on `127.0.0.1:9376`. Self-hosters can override
with `--config <path>` or `PROXY_*` environment variables; inspect what's actually in
effect with:

```sh
zs-proxy config path              # which config file would be loaded
zs-proxy config print-effective   # merged effective config (defaults + file + env + flags)
```

`PROXY_CONFIG` sets the config path without passing `--config`, and
`PROXY_ZS_CHECK_UPDATES=false` silences the once-daily "newer version available" notice.

→ [Configuration](https://docs.zerosignal.ai/using-the-proxy/configuration) ·
[Routing preferences](https://docs.zerosignal.ai/reference/routing-preferences)

## Documentation

| | |
|---|---|
| [What is the proxy](https://docs.zerosignal.ai/using-the-proxy/overview) | What it is, who it's for, how it relates to the chat app |
| [Quick start](https://docs.zerosignal.ai/using-the-proxy/quick-start) | Account → install → sign in → start → connect |
| [Connecting AI tools](https://docs.zerosignal.ai/using-the-proxy/connecting-tools) | The `connect` command, supported tools, manual setup |
| [How-to guides](https://docs.zerosignal.ai/using-the-proxy/guides) | Per-app setup for opencode, Codex, Aider, SillyTavern, Open WebUI, LibreChat, … |
| [MCP servers](https://docs.zerosignal.ai/using-the-proxy/mcp) | Using MCP through the proxy |
| [Wallet & funding](https://docs.zerosignal.ai/using-the-proxy/wallet-and-funding) | Every way to set up a wallet, funding, the prepaid ticket pool |
| [Configuration](https://docs.zerosignal.ai/using-the-proxy/configuration) | `config.yaml`, env overrides, spend caps, operator selection |
| [Running as a service](https://docs.zerosignal.ai/using-the-proxy/running-as-a-service) | launchd / systemd / Windows service |
| [Proxy CLI reference](https://docs.zerosignal.ai/reference/cli-1) | Every command and flag |
| [Routing preferences](https://docs.zerosignal.ai/reference/routing-preferences) | Pin operators, price ceilings, per-request relay |
| [Pricing](https://docs.zerosignal.ai/for-users/pricing) | What a request costs and how the fee breaks down |
| [Privacy & security](https://docs.zerosignal.ai/for-users/privacy) | End-to-end encryption, relays, what each party sees |
| [Troubleshooting](https://docs.zerosignal.ai/for-users/troubleshooting#using-the-proxy) | Common problems and fixes |

Running a node instead of using one? See the
[operator guide](https://docs.zerosignal.ai/for-operators/what-is-an-operator).

## Building from source

```sh
go build -o zs-proxy .        # or: make zs-proxy   → out/zs-proxy
make docker                   # container image (see Docker above)
go test ./...
```

Requires Go 1.27. The protocol, routing and payment logic live in the
[ZeroSignal SDK](https://github.com/TxnLab/zerosignal) (`github.com/TxnLab/zerosignal/go/zs`);
this module is the CLI, daemon and OS-service host around it. A build from source stores a
new wallet in an encrypted file rather than the OS keychain, since only a code-signed binary
can use the macOS Keychain without prompting.

[`DEVELOPMENT.md`](./DEVELOPMENT.md) is the developer reference (HTTP surface, request flow,
configuration internals), and [`RELEASE.md`](./RELEASE.md) covers signing and releasing.

## License

[Apache License 2.0](./LICENSE).

---

Releases are published by [goreleaser](https://goreleaser.com).
The macOS binary is a code-signed, notarized universal binary.
