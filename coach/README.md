# Claude as your probar coach

This directory turns Claude into a personal strength coach that reads your real
training history from the probar API and programs your next block every couple of
weeks. New workouts flow in through the **live API** — no rebuild or commit
needed, so code and content stay separate.

- [`PROMPT.md`](PROMPT.md) — the coaching system prompt (progression rules +
  safety guardrails + the exact program JSON schema).
- [`update-workout.sh`](update-workout.sh) — fetch coaching context and upload a
  new block. `context` / `propose block.json` / `activate <id>`.

## How the loop works

1. The coach reads `GET /api/{profile,settings,programs,sessions}`.
2. It reasons about progression, adherence, and your hard constraints.
3. It uploads a new program (`author:"coach"`) and, by default, marks it
   **proposed** — the app shows "New block from your coach — Review" and you tap
   **Accept**. Flip **Auto-activate** on in the Programs tab once you trust it.
4. Every block is versioned; you can always revert to an earlier one.

## Ways to run it (simplest first)

All of these run on a machine on your LAN — nothing is exposed to the public
internet, matching probar's pull-based CI posture.

### 1. `/coach` — interactive (start here)
From Claude Code in this repo, run **`/coach`**
([`.claude/skills/coach/SKILL.md`](../.claude/skills/coach/SKILL.md)). It pulls
the context, shows you a session table, reads your notes back to you, and
proposes the block in prose **before** writing any JSON — so you can say "no, the
carries wreck my shoulder" while it still matters. Nothing is uploaded without
your go-ahead.

This is the one to reach for. Coaching is a conversation, and the notes you leave
are only half the signal; the other half is you reacting to the proposal.

### 2. The `trainer` subagent — hands-off, one run
[`.claude/agents/trainer.md`](../.claude/agents/trainer.md) does the same job in
its own context window and reports back a finished proposal. Useful when the
50+-session history would crowd out whatever else you're working on, and it's
what a schedule should invoke. Ask for it by name:
> "Use the trainer subagent to reassess my block."

### 3. What does NOT work: cloud scheduled tasks

Worth stating plainly, because it is the first thing anyone reaches for and it
fails for a reason no prompt can fix.

> `probar.k8s.home` resolves to `192.168.68.203` — an RFC1918 address served by a
> local resolver. A cloud scheduled task (`/schedule`) runs in Anthropic's
> infrastructure and cannot route to it, so every API call fails. **Anything that
> automates this has to run on the LAN.** In practice that means option 4: the
> cluster itself.
>
> Running Claude Code headless on a Mac via `launchd` would also work in
> principle, but needs a machine that can run Claude Code.

Two things worth knowing before automating at all:

- An unattended run can propose a block but **cannot ask you what hurt this
  week.** It only knows what you logged, which is the whole argument for the
  in-app RPE and note prompts.
- Nothing auto-activates. `autoActivate` is false and the job never writes
  `activeProgramId`, so the worst case of a bad unattended run is a block you
  decline. The app's "New block from your coach" banner is also the
  notification — you don't need a separate one.

### 4. In-cluster CronJob (fully autonomous — the end state)
[`cmd/coach`](../cmd/coach/main.go) is a second binary in the same image, run
**daily** by a CronJob in the Helm chart, which lives in the separate
[`charts`](https://github.com/vanabbott/charts) repo at `probar/templates/coach-cronjob.yaml`
(the `probar/` chart in *this* repo is a scaffold and is not what the cluster runs).
It needs no laptop: the cluster is always on and `probar.k8s.home` is a LAN
address, which is exactly what rules out a cloud scheduled task.

```bash
kubectl create secret generic probar-anthropic --from-literal=apiKey=sk-ant-...
# from a checkout of the charts repo
helm upgrade probar ./probar --set coach.enabled=true --set coach.dryRun=true
```

Leave `coach.dryRun=true` for the first few runs — it logs the block it would
propose and writes nothing. Watch it with
`kubectl logs -l app.kubernetes.io/component=coach --tail=100`.

**Three tiers, so a daily cadence stays cheap and doesn't churn the program:**

| Tier | Cost | Runs when |
|---|---|---|
| 1. Gate | free, no model call | always; exits unless a session is dated today |
| 2. Triage | ~3k tokens, `effort: low` | a session was logged today |
| 3. Reprogram | ~30k tokens, `effort: high` | block ≥ `blockAgeDays` old, **or** triage says `urgent` |

Daily *triage* rather than daily *re-programming* is the whole point. The
progression rules in `PROMPT.md` compare several sessions at the **same**
prescription, so re-programming after every workout would leave the coach unable
to read the effect of its own last block — and would cost ~5× more. Meanwhile the
cheap tier reads your notes the day you write them: the shoulder complaint in the
November 2026 logs sat unread for three weeks, and that is the failure this fixes.

At three workouts a week that's ~156 triage runs and ~26 full runs, about
**$8/year** on `claude-sonnet-5-5`. Note this is Anthropic API billing, which is
**separate from a Claude subscription** — it draws on prepaid credits.

Token shaping worth knowing about, all in `cmd/coach`:

- Only the **active** program is sent, never the library. Every block is kept as
  history, so `/api/programs` is ~44KB and growing; the active one is ~8KB.
- Sessions are **pre-digested into a table** (date, day, sets, RPE, swim, note)
  plus a per-exercise weight history, instead of raw JSON — the same information
  in roughly an eighth of the tokens, in the shape the coach reasons over anyway.
- **No prompt caching.** Cache TTL is 5 minutes or 1 hour and these runs are 24
  hours apart, so `cache_control` here would be cargo cult.

**Known gaps.** A session logged after the scheduled hour misses same-day triage
and is picked up by the next full run. And `PROMPT.md` tells the coach to record a
new limitation in `profile.injuries`; the unattended job proposes the block but
does **not** write the profile, so that still wants an interactive `/coach` run.

## Configuration

| Env | Default | Notes |
|-----|---------|-------|
| `PROBAR_URL` | `https://probar.k8s.home` | Base URL of the app. |
| `PROBAR_WRITE_TOKEN` | _(unset)_ | Only needed if the server sets `PROBAR_WRITE_TOKEN`; sent as a bearer token on writes. |
| `PROBAR_INSECURE` | _(unset)_ | Set to `1` to skip TLS verification (`curl -k`). Only needed on a machine that does not trust the cluster's internal CA. |

## Example

```bash
# 1. Gather context for the coach
./coach/update-workout.sh context > context.txt

# 2. Hand context.txt + PROMPT.md to Claude; save its JSON reply as block.json

# 3. Upload it for review
./coach/update-workout.sh propose block.json
# → open the app, Programs tab, and Accept the new block
```
