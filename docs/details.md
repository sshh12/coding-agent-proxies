# Details

The [README](../README.md) is the place to start. This page has the exact rules, all commands and all settings.

* [Words](#words)
* [What pays, exactly](#what-pays-exactly)
* [Accounts](#accounts)
* [The same settings on every account](#the-same-settings-on-every-account)
* [API keys and budgets](#api-keys-and-budgets)
* [A subscription's monthly API credit](#a-subscriptions-monthly-api-credit)
* [What is counted](#what-is-counted)
* [Commands](#commands)
* [Settings](#settings)
* [Prices](#prices)
* [How sessions are connected](#how-sessions-are-connected)
* [Known issues](#known-issues)
* [Running it on a server](#running-it-on-a-server)
* [Removing it](#removing-it)
* [Tests](#tests)

## Words

* **Included usage**: what your Claude or ChatGPT subscription covers. It has limits that reset.
* **API budget**: an amount per month that one or more of your API keys may spend.
* **Usage credits**: a subscription's own paid extra usage, if you turned that on with the provider.
* **The local proxy**: the background program on this computer that every session goes through.

## What pays, exactly

`claude-auto` and `codex-auto` decide this for every request and every model: included usage of the session's account,
then API budgets, then usage credits of the same account.

* Limits are read from every response and from the page behind `/usage`, every 5 minutes. A limit can be for 5 hours, a week,
  all models or one model. New kinds are shown too.
* Resets, early resets, upgrades, downgrades and promotions (such as double usage for a few weeks) are picked up from those
  same numbers.
* With usage credits turned on, a subscription bills the request that crosses 100%. So API keys go first from 98% of a 5-hour
  limit and 99% of a weekly one.
* Claude's fast mode is never part of a subscription, so those requests start with your API budgets.
* A key that is refused, out of money or can't use a model is passed over for the next one.
* Short "slow down" replies are waited out. They don't count as a used-up subscription.
* Once a provider has begun to answer, a request is never sent again somewhere else.

**Sessions never change account by themselves.** If the subscription is used up, no API budget can pay, and another of your
accounts still has included usage, the session stops before spending usage credits and says so. Exit, press **s**, and
the same conversation opens on the other account. You are also asked when you start or exit while the subscription is used up,
even if an API budget can pay.

If the local proxy ever dies while a session is open, that session starts it again within seconds.

## Accounts

The install script finds the Claude and Codex logins in your home folder (`~/.claude`, `~/.claude-work`, `~/.codex`, ...).
An extra account goes before the default one. `cap use` changes which one new sessions start on.

```powershell
cap accounts                       # list them. * marks where new sessions start
cap use claude                     # start new sessions on another account (also in the widget and dashboard)
claude-auto --account claude       # only this session
cap accounts detect                # after signing in to another account
cap accounts add --tool claude --id work --name "Work Claude" --dir D:\claude-work   # a login in any other folder
cap accounts rename claude-work "Work Claude" --aliases work,office
```

The local proxy passes on the login that Claude Code or Codex sent with the request, only to the provider it belongs to. It
reads login files to ask how much usage is left. It never copies, stores or renews a login.

## The same settings on every account

Claude Code and Codex keep settings per account, and a conversation that moves gets the settings of the account it moves to. So it
could suddenly stop asking for permission, or miss a skill. When your accounts differ, the **Overview** tab says so. **Sync settings**
there shows what would change and copies one account's settings to all the others, or to the ones you choose.

| | Claude Code | Codex |
| --- | --- | --- |
| Made the same | `settings.json` | `config.toml` |
| Added or replaced | `CLAUDE.md`, `keybindings.json`, agents, commands, output styles, rules, skills | `AGENTS.md`, prompts, rules, skills |
| Stays as it is | the login and settings about signing in, conversations, memory | the same |
| To do yourself | MCP servers added with `claude mcp add`, installing plugins. The dashboard lists what is missing | |

* What gets replaced is saved in a `settings-backup` folder in that account's folder first.
* Skills, agents and the like that only the other account has stay there.
* It copies once, when you press the button. Later changes aren't copied by themselves.

## API keys and budgets

A **budget** is an amount per calendar month. It covers one key, or several keys that share it. Keys are used in order. A
budget without an amount has no limit.

On the **API Keys** tab you can add, test, rename, replace, reorder, turn off or delete keys, and add or change
budgets. Everything is stored in `secrets/keys.json` (ignored by git, only readable by you). You can edit that file too:
changes apply within a second, and a file with a mistake is ignored until it is fixed.

```powershell
cap keys list                   # your keys, in the order they are used, and their budgets
cap keys test                   # ask each provider whether the key works
cap keys import some.env        # picks up ANTHROPIC_API_KEY / OPENAI_API_KEY
cap limit                       # what this month has cost so far, per budget
cap limit set 500               # the first budget: at most $500 per calendar month
cap limit set 200 "Side project"
cap limit off "Side project"    # no limit
```

* A change applies to the very next request.
* The request that crosses the line is allowed to finish, because its cost isn't known until it ends. So a budget can be exceeded
  by at most one request per open session.
* A model without a price yet counts at the price of the model with the most similar name. An answer that was cut off
  counts with an estimate of its tokens.
* Listing models and counting tokens is free and keeps working.
* **Spending follows the actual secret**, not the key's name. A new key, or a key whose secret you replace, gets its own line
  ("main …a1B2" and "main …x9Qk"), and renaming a key keeps its history together. Replaced and deleted keys stay in `keys.json`
  as names and dates, without the secret. What they spent this month still counts against their budget.
* If you move a key to another budget, what it spent this month moves along.
* If your project's own code calls Anthropic with its own key through an inherited `ANTHROPIC_BASE_URL`, it still bills
  *that* key. Those requests are never counted against a budget or blocked.

## A subscription's monthly API credit

Claude Max, Ultra and Team plans [come with API credit](https://support.claude.com/en/articles/17154008) that is granted when
the plan renews and expires a month later. On the **API Keys** tab, choose **monthly credit** and enter the amount granted, what
the Console says is left, when it expires, and the subscription it comes with.

* It follows the grant's own dates instead of the calendar month.
* **It only pays for `claude -p` and the Agent SDK.** Anthropic doesn't let the credit cover interactive Claude Code: that would be
  billed to the balance you bought. Interactive sessions skip the key and go on to the next way to pay.
* When the next month begins, it waits six hours for the new credit to arrive. If the plan isn't the same any more, it stops and asks
  you to check, because without a new credit the key would spend your own money.
* It stops 1% before the end, for the same reason.
* Only requests that go through the local proxy are counted. If other programs use the credit as well, enter what is left again now
  and then: Anthropic has no way for programs to ask.

## What is counted

* **Overview tab and widget:** a subscription's limits cover all use of it, also from the apps and other computers.
* **Usage tab:** Claude Code and Codex sessions on this computer. The providers only tell how much of a limit is used right now, so
  the time before the local proxy first asked is estimated from your sessions.
* **Requests tab:** every request that went through the local proxy.
* **In the terminal:** each command says what will pay when it starts, and what the session used when it ends.
* **Prometheus:** `GET /metrics` has requests, tokens and cost by provider, key, model and program, and `cap_month_spend_usd` and
  `cap_month_limit_usd` for each budget.

**Codex can show 0% after a request.** The weekly percentage comes from ChatGPT. When it reports zero, the dashboard and
widget also show how many requests this PC recorded for that subscription since the weekly reset, if any. The reset can
fall in the middle of the calendar week shown in the Usage table.

**Plain `claude` and `codex` sessions** are counted too. The local proxy reads them from the conversation logs these programs keep on
this computer, once a minute. It takes the time, model, token counts, folder and ids of each answer, and nothing of what was
written. They show up as "Subscription, other sessions", because the logs don't say whether included usage or usage credits
paid. They never count against a budget. Not included: the Claude and ChatGPT apps, other computers, and
conversations that Codex has already compressed (`.jsonl.zst`).

Costs are computed from the token counts each response reports (input, cache reads, 5-minute and 1-hour cache writes, output
including reasoning, web searches), including long-context prices, OpenAI service tiers, and Anthropic's fast mode and US-only prices.
Every row keeps the provider's own usage numbers, so history can be priced again (`cap pricing reprice --all`).

The usage chart groups nested worktrees by the enclosing checkout when session or Git metadata identifies it.
Separate top-level folders stay separate. When the checkout is unknown, the recorded project name stays in place.
The history scanner looks back 731 days for local logs so the previous calendar year can be included.

Weekly forecasts weight the latest 1, 2 and 4 hours of provider readings at 60%, 30% and 10%. API budgets use
the latest two hours of spend. A budget with no recent spend can show a longer average of up to seven days.
Each rate already includes concurrent sessions. Hover or focus a run-out estimate for its local date and time.
The estimates assume the same load continues through the reset.

To compare rates on your own data, run `python scripts/backtest_pace.py` from the checkout. This optional
read-only check scores overlapping 1, 2 and 4 hour forecasts with at least one recently active session.
The continuous subset also has activity throughout the forecast. Lower errors mean closer estimates of usage.
API comparisons use individual keys with at least $1 of spend in a month, since keys can move between budgets.

## Commands

`cap` without anything after it lists them all. The ones not mentioned elsewhere on this page:

```powershell
cap ui                          # open the dashboard
cap usage --period month        # choose day, week, month, quarter or year
cap usage --all --by project    # with subscriptions, by project. Also: model, key, client, billing
cap summary --json              # this month's spend on API keys, by program
cap status                      # is the local proxy running, and where is everything
cap start | stop | restart
```

`cap usage` shows your API keys only, unless you add `--all`. Show one key with `--key <id|label>`, more periods with `--n`, and
data for scripts with `--json`.

## Settings

Set these as environment variables, then run `cap restart`.

| Variable | Default | What it does |
| --- | --- | --- |
| `CAP_FISCAL_START_MONTH` | `1` | The month your fiscal year starts in. With `2`, Q1 is February to April |
| `CAP_TZ` | your system's | Time zone for days, weeks and months, such as `America/New_York` |
| `CAP_ADDR` | `127.0.0.1:8484` | Address of the local proxy |
| `CAP_HISTORY` | `1` | `0` stops reading the logs of plain `claude` and `codex` |
| `CAP_QUIET` | `0` | `1` hides the lines that `claude-auto` and `codex-auto` print |
| `CAP_PRICING_AUTO` | `1` | `0` turns off the daily price update |
| `CAP_PRICING_INTERVAL` | `24h` | How often to look for new prices |
| `CAP_PRICING_MIN_AGE` | `72h` | How long a price list must have been public before it is used |
| `CAP_HOME` | the repo's folder | Where `secrets` and `data` are kept |

## Prices

Prices come from LiteLLM's `model_prices_and_context_window.json`: **only that file**, never the LiteLLM package or its code. It is
only read as data, with checks that reject absurd or negative prices.

* **Built in:** `internal/pricing/data/litellm.json`, a filtered copy from one exact release commit, with the original's SHA-256.
* **Daily updates:** the local proxy looks for the newest stable release that has been public for at least **3 days**, because a
  tampered release is usually pulled within hours. It downloads the file at that release's exact commit, checks it and saves it
  to `data/pricing/litellm.json`. It never goes back to an older release by itself.
* **Held for review:** if any model's price would change more than **2×**, or more than 10% of the models would disappear, the
  update waits. The dashboard says so, and `cap pricing accept` installs it.
* Only requests that had no price yet are priced again. The rest keep the price of their time.
* **Your own prices:** put them in `data/pricing-overrides.json`. Models newer than any release go in
  `internal/pricing/data/overrides.json`, with a source.

```powershell
cap pricing info                       # active list, last and next check, anything held
cap pricing check | accept | rollback
cap pricing update --tag v1.111.0      # for development: change the built-in list
```

## How sessions are connected

* **One Go program** (`bin/cap.exe`) is installed under several names. It acts on its own name.
* **Your settings are used, and only changed if you press Sync settings.** Claude Code gets its address through the environment. Codex keeps its built-in `openai`
  provider and only its address changes (`-c openai_base_url=...`), which is what keeps `codex resume` working.
* **API keys are added by the local proxy.** Claude Code, Codex and the commands they run get a local access token instead.
* **The widget** (`widget/`, C#) only draws what the local proxy says at `/api/status`.

## Known issues

* **Remote Control doesn't work in these sessions.** Claude Code turns it off whenever requests go through a proxy.
* After Codex *compacts* a conversation, only the account or OpenAI organization that wrote the summary can read it. If that happened
  on your subscription and it then runs out, an API key can't continue that conversation. The session says so. The same goes for
  two OpenAI keys from different organizations.
* Codex shows "Running without the shared background server… requires embedded mode" because of the `-c` option. That is expected.
* With a ChatGPT login, [OpenAI makes automatic safety reviews free](https://help.openai.com/en/articles/11369540-using-codex-with-your-chatgpt-plan).
  The dashboard keeps `codex-auto-review` requests and tokens visible, assigns them $0 cost and value, and excludes
  them from plan limits. API key requests still use API pricing.
* Claude's thinking blocks belong to the account that made them. After a switch between subscription and API key, the API drops older
  ones without billing them. The conversation's text carries over.

## Running it on a server

`Dockerfile` builds a small image for paying with API keys from other computers. `claude-auto` and `codex-auto` don't work with
it, only plain Claude Code pointed at it. On an address other than this computer, it needs `CAP_ALLOW_REMOTE=1`, only
uses your API keys, and asks for a login on the dashboard (`/login?token=<admin token>`). Put TLS in front of it.

```powershell
$env:ANTHROPIC_BASE_URL = "https://cap.example.com/anthropic"
$env:ANTHROPIC_AUTH_TOKEN = "<client token from secrets/keys.json>"
claude
```

## Removing it

```powershell
bin\AIUsageWidget.exe --uninstall   # its shortcuts
bin\AIUsageWidget.exe --exit
bin\cap.exe stop
```

Then delete the folder and take its `bin` folder off your user PATH. Your Claude Code and Codex settings, logins and conversations
were never moved, so nothing else needs undoing.

## Tests

```powershell
go test ./...                                         # everything in Go, against fake providers
tests\e2e\.venv\Scripts\python tests\e2e\run_auto.py  # the real programs, fake providers. Free, about 40 seconds
tests\e2e\.venv\Scripts\python tests\e2e\run_e2e.py   # with your real subscriptions, incl. both interactive screens
```

Setup for the last two:

```powershell
uv venv tests\e2e\.venv --python 3.10
uv pip install --python tests\e2e\.venv\Scripts\python.exe -r tests\e2e\requirements.txt
```

`run_e2e.py` drives both programs' own screens through a real Windows terminal, resumes conversations from plain `claude` and
`codex` and back, and checks that your normal settings and logins are untouched. It uses cheap models and a little of your
subscriptions' included usage.
