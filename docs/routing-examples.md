# Routing examples

Each example is a complete policy for `apx claude` and `apx codex`. Use **Overview → Routing rules**
to preview a draft. Replace the sample project names and account, key and budget IDs before using it.
To test a file without saving it or sending a model request, run these commands from a project folder.

```powershell
apx routing check draft.txt
apx routing preview claude --rules draft.txt
apx routing preview claude --rules draft.txt --print --exhausted
apx routing preview codex --rules draft.txt --exhausted
```

The [language reference](details.md#routing-rules) explains each field. The first matching line for
each candidate sets its priority. If no eligible source matches, the request stops. Every example
below omits an explicit paid usage credit route. Providers can still bill a request that crosses a
limit if you enable extra usage with them. Disable it there if you need a hard stop.

## 1. Choose the subscription and API budget by project

A contractor has work and home subscriptions for each tool. **Client App** should use the company
budget as soon as the active subscription reaches 95% usage. **sandbox** should stay on the
subscription until it runs out, then use the personal budget.

```text
start
  login if project = "Client App" and account = claude-work
  login if project = "Client App" and account = codex-work
  login if project = sandbox and account = claude-home
  login if project = sandbox and account = codex-home

live
  api_budget if project = "Client App" and budget = company and plan_remaining <= 5%
  included
  api_budget if project = "Client App" and budget = company
  api_budget if project = sandbox and budget = personal

handoff
  off
```

At 94% on Client App, the subscription pays first. At 95%, the first API rule wins. If the company
budget is unavailable, the plan can still pay. The second company rule catches an earlier refusal.
Once the limit resets, the next request checks the new balance. An unmatched project has no automatic
start. An explicit `--account` still permits that login's included usage.

Copy the project label exactly from **Usage → Group chart & table by → Project**. Nested worktrees use the same label
as the enclosing checkout. Two folders grouped under one label share a condition. Project names are
routing preferences, so avoid relying on a folder name alone to enforce client isolation.

## 2. Spend the monthly grant first

One person owns several interchangeable subscriptions and API budgets. Claude print jobs should use
a qualifying grant before touching a subscription. Interactive Claude and Codex skip that grant.
The previous login for this checkout wins among plans with safe headroom.

```text
start
  login by project, remaining if eligible(included) and not near_limit
  login by remaining

live
  api_credit if tool = claude
  included unless near_limit
  api_budget
  included

handoff
  login by remaining if exhausted
```

To spend all eligible API funding first, move `api_budget` immediately after `api_credit` and remove
`included unless near_limit`. The remaining `included` line handles fallback.

## 3. Keep work and personal spending separate by login

A developer uses a personal login by default for new sessions and adds `--account claude-work` or
`--account codex-work` for work. A home session should never select a company key. No automatic
handoff should suggest the other identity.

```text
start
  login if account = claude-home
  login if account = codex-home

live
  included unless near_limit
  api_credit if account = claude-work and budget = team-grant
  api_budget if account = claude-work and budget = company
  api_budget if account = codex-work and budget = company
  api_budget if account = claude-home and budget = personal and usd_left > 5
  api_budget if account = codex-home and budget = personal and usd_left > 5

handoff
  off
```

With $4 in the personal budget and no included usage, the home session stops even if the company
budget is full. The chosen login determines the budget in this policy. For a work project that should
always select work automatically, use the project conditions in example 1.

## 4. Several long-running projects share a set of subscriptions

A developer runs several agents at once. Keep the last login for a checkout when it has at least
two hours of estimated runway and 15% remaining. Otherwise favor the plan with the most headroom.
Below 45 minutes, prefer an eligible grant and offer a longer-lasting subscription on interactive exit.

```text
start
  login by project, remaining if eligible(included) and remaining >= 15% and runway >= 2h
  login by remaining if eligible(included) and not near_limit
  login by project if unknown
  login by project

live
  api_credit if tool = claude and plan_runway < 45m
  included unless near_limit
  api_credit if tool = claude
  api_budget by runway, usd_left if usd_left > 10 and runway >= 2h
  api_budget by usd_left if usd_left > 10

handoff
  login by runway, remaining if plan_runway < 45m and runway >= 2h and remaining >= 15%
  login by remaining if exhausted
```

The weekly forecast reflects recent aggregate consumption. The percentage guard also considers
shorter applicable windows. Missing estimates fall through to the next tier. Simultaneous launches
can choose the same login before the provider reports new usage. This policy does not reserve slots.

## 5. Keep the last $25 of a shared budget for releases

Regular jobs may use a shared budget above $25. A release engineer runs
`apx codex --account codex-release` to access the rest and then a separate incident budget.

```text
start
  login by project, remaining if eligible(included) and not near_limit and not account = codex-release
  login by project if not account = codex-release

live
  included unless near_limit
  api_budget if budget = shared and usd_left > 25
  api_budget if account = codex-release and budget = shared
  api_budget if account = codex-release and budget = incident

handoff
  off
```

The $25 check uses completed spend. Several requests may start just above that amount. For an
independent incident allowance, put the incident key on its own budget and leave it out of ordinary
rules. Reordering keys on one shared budget does not split its balance.

## 6. CI jobs and interactive work have different payers

A team runs `apx claude --account build -p ...` in CI. Build jobs may use their grant and CI budget.
Interactive work stays on included usage. The CI budget is still available when the grant is exhausted.

```text
start
  login if account = claude-work
  login by project, remaining if tool = codex

live
  api_credit if account = build and budget = team-grant
  api_budget if account = build and budget = ci
  included if account = claude-work and not near_limit
  included if tool = codex and not near_limit

handoff
  off
```

This separates work by login. Running an interactive command with `--account build` also allows
the CI budget. A grant being unavailable does not establish whether a command is interactive.

## Where the rules stop

| Decision | Where it happens |
| --- | --- |
| New login, funding order, project conditions and handoff preferences | The three DSL sections. `--account` overrides only the starting login. |
| Equally ranked API keys | Configured key order breaks ties. Use `key = primary` to choose one key explicitly. |
| Eligibility, spending caps, grant reserves, provider restrictions and no replay after output starts | The proxy enforces these even if a rule would prefer a different outcome. |
| Temporary throttling | The proxy waits out short delays and protects against switching to paid extras after a transient key throttle. A series of separate throttles can make a key unavailable. |
| Resume and handoff | Named resumes keep the latest transcript owner. Unnamed resumes prefer the checkout's last login. Handoff requires confirmation after exit. |
| Direct API clients | Calls made with the proxy's client token use provider key order independently of the auto policy. |
| Dashboard and widget | The server evaluates preview drafts. The status cards report recent outcomes. |

## Possible extensions

These are design ideas. The parser does not accept them today.

1. **Distinguish interactive and batch work.** A `mode` condition would let one login use a CI budget
   for batch jobs and a different budget for interactive sessions. It should come from the launch
   command and remain consistent in previews, live requests and handoffs. Grant eligibility is a
   separate question that also depends on balance and key health.
2. **Spread work across logins.** A `recent_sessions` condition could count distinct sessions seen in
   the last 30 minutes, using the dashboard's definition. This would help spread launches without
   multiplying a consumption rate that already includes concurrent work. A strict cap would require
   the proxy to reserve capacity when a session starts.
3. **Separate throttling from exhaustion.** A `throttled` condition would let a user defer API spending
   and wait during a temporary slowdown. The proxy would still classify errors,
   enforce bounded retries and protect against replay after output starts.
4. **Specify direct API ordering.** A separate `direct` section could rank API keys for clients
   without a subscription login. It would need a migration that preserves direct key order and
   a preview that distinguishes interactive Claude requests from grant-eligible SDK requests.
