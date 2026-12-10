---
name: coach
description: Run a probar coaching review — pull training history from the probar API, analyze progression, adherence and injury signals, and propose an updated workout block. Use when asked to review training, check progress, reassess the current block, or program new workouts.
---

# Probar coaching run

An interactive coaching review. Unlike the `trainer` subagent (same job, run
unattended), this one happens in the open so Van sees the reasoning and can push
back before anything is uploaded — which matters, because he is the one who knows
what hurt this week.

`coach/PROMPT.md` is the authority on coaching policy. Read it first, every run.

## Step 1 — Pull the context

```bash
./coach/update-workout.sh context
```

HTTPS only; set `PROBAR_INSECURE=1` on a host that doesn't trust the cluster CA
(the Windows box needs it, the Mac doesn't). A plain-text `404 page not found` on
every path means the wrong scheme, not a dead pod.

The sessions payload is large. Write it to the scratchpad and summarize rather
than reading it inline.

## Step 2 — Show him the state of play

Before any opinions, put up one table — a row per session for the current block:
date, day, sets done/planned, RPE, swim distance, note. This is the shared
evidence for everything that follows, and he'll spot things in it you won't.

Then, in a few lines: weeks that met `weeklyGoal`, the current streak, any PRs,
where RPE is landing, and total swim volume.

## Step 3 — Read the notes out loud

**Do this before discussing load.** Quote any note reporting pain, a substituted
exercise, or a skipped movement, and say what you intend to do about it. Per
`PROMPT.md`, a new pain complaint outranks every progression rule and the
offending movement comes out this block — not at reduced load, out.

A movement at 0 sets with a note explaining why is a decision, not a gap.

## Step 4 — Propose the block in prose first

Say what changes and why, each load tied to the session that justifies it, plus
what you're deliberately leaving alone. **Then stop and let him respond.** He
trains in the actual gym with the actual shoulder; a block he disagrees with is a
block he'll silently skip, and then the log stops telling you the truth.

Only write the JSON once he's had a chance to react.

## Step 5 — Upload, with his say-so

Confirm before writing anything to the API, then:

```bash
./coach/update-workout.sh propose block.json
```

No `python3` on the Windows box, so do it in two steps and parse with PowerShell.
This recipe is verified working — three non-obvious things will bite you
otherwise, all three noted inline:

```powershell
$enc = New-Object System.Text.UTF8Encoding $false   # no BOM - Go's json decoder rejects one

# 1. POST the block (curl.exe, NOT curl - in PS 5.1 `curl` is an alias for
#    Invoke-WebRequest, which has no -s/-k and fails with a parameter error)
& curl.exe -sSk -X POST https://probar.k8s.home/api/programs `
    -H 'Content-Type: application/json' --data-binary '@block.json' `
    -w '\nHTTP %{http_code}\n' -o created.json
$newId = (Get-Content created.json -Raw -Encoding utf8 | ConvertFrom-Json).id

# 2. Repoint proposedProgramId - send the COMPLETE settings object.
#    The key is ABSENT once a block has been accepted, so assigning to it
#    throws PropertyNotFound. Add-Member when it is missing.
$s = & curl.exe -sk https://probar.k8s.home/api/settings | ConvertFrom-Json
if ($s.PSObject.Properties.Name -notcontains 'proposedProgramId') {
  $s | Add-Member -NotePropertyName proposedProgramId -NotePropertyValue $newId
} else { $s.proposedProgramId = $newId }
[System.IO.File]::WriteAllText("settings.json", ($s | ConvertTo-Json -Compress -Depth 10), $enc)
& curl.exe -sSk -X PUT https://probar.k8s.home/api/settings `
    -H 'Content-Type: application/json' --data-binary '@settings.json' -w '\nHTTP %{http_code}\n'
```

`-Depth 10` matters: `ConvertTo-Json` silently truncates nested objects past
depth 2 by default, which would mangle `earnedBadges`.

Writing the block file itself: a bash heredoc fails on the apostrophes in
exercise names (`Farmer's Carry`, `Child's Pose`). Use the Write tool.

Afterwards, read `/api/settings`, `/api/profile` and `/api/programs` back from
the server and confirm: `activeProgramId` unchanged, `proposedProgramId` is the
new id, `constraints` still has every entry, and the library grew by exactly one.

Hard rules, both of which have bitten this app before:

- **Propose only.** `autoActivate` is false; Van taps Accept himself. Never set
  `activeProgramId`.
- **Never delete a program.** Blocks are history.
- **Send complete objects** on any `PUT`. A partial `PUT /api/profile` is what
  nulled `constraints` once already.

## Step 6 — Close

Tell him the new program id, where to tap Accept (Programs tab → "New block from
your coach"), and the one thing to watch this block. If a note reported pain,
that's the thing.
