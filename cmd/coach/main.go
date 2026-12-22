// Command coach is the unattended probar coaching job, run daily by a
// Kubernetes CronJob (see probar/templates/coach-cronjob.yaml).
//
// It runs in three tiers so that a daily cadence costs almost nothing and does
// not churn the training program:
//
//  1. GATE (free) — did a session get logged today? If not, exit. No model call.
//  2. TRIAGE (~3k tokens, low effort) — show the model only today's session, the
//     active program's exercises, and the hard constraints. One question: does
//     anything here need attention before the next scheduled block?
//  3. REPROGRAM (~30k tokens, high effort) — only when the active block is old
//     enough, or triage flagged something urgent. This is the full review.
//
// Why tiered: PROMPT.md's progression rules compare several sessions at the SAME
// prescription. Re-programming after every workout would leave the coach unable
// to read the effect of its own last block, so the expensive tier is rate-limited
// by block age while the cheap tier watches the notes daily. Catching a new pain
// complaint the day it is written is the entire point — the shoulder complaint in
// the Nov 2026 logs sat unread for three weeks.
//
// Deliberately stdlib-only. This module has no dependencies and an empty go.sum;
// one POST to /v1/messages is not worth giving that up.
//
// It PROPOSES and never activates: settings.activeProgramId is never written, and
// no program is ever deleted.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	// Embeds the timezone database. distroless/static carries no /usr/share/zoneinfo,
	// so without this time.LoadLocation fails and every date comparison silently
	// runs in UTC — which would misjudge "today" for evening workouts.
	_ "time/tzdata"
)

// ---------------------------------------------------------------------------
// Configuration
// ---------------------------------------------------------------------------

type config struct {
	probarURL  string
	writeToken string
	apiKey     string
	apiVersion string
	model      string
	promptPath string
	loc        *time.Location
	blockAge   int  // days before the expensive tier may run
	force      bool // skip the gate and the age check (for a manual run)
	dryRun     bool // do everything except the two writes
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadConfig() (config, error) {
	c := config{
		probarURL:  strings.TrimRight(env("PROBAR_URL", "http://probar:8080"), "/"),
		writeToken: os.Getenv("PROBAR_WRITE_TOKEN"),
		apiKey:     os.Getenv("ANTHROPIC_API_KEY"),
		// Pinned here rather than hardcoded in the request so the version can be
		// moved without rebuilding the image.
		apiVersion: env("ANTHROPIC_VERSION", "2023-06-01"),
		model:      env("ANTHROPIC_MODEL", "claude-sonnet-5-5"),
		promptPath: env("COACH_PROMPT_PATH", "/etc/coach/PROMPT.md"),
		force:      os.Getenv("COACH_FORCE") != "",
		dryRun:     os.Getenv("COACH_DRY_RUN") != "",
	}

	if c.apiKey == "" {
		return c, errors.New("ANTHROPIC_API_KEY is not set")
	}

	tz := env("TZ", "America/New_York")
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return c, fmt.Errorf("load timezone %q: %w", tz, err)
	}
	c.loc = loc

	c.blockAge = 12
	if v := os.Getenv("COACH_BLOCK_AGE_DAYS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return c, fmt.Errorf("COACH_BLOCK_AGE_DAYS must be a positive integer, got %q", v)
		}
		c.blockAge = n
	}

	return c, nil
}

// ---------------------------------------------------------------------------
// probar API types — only the fields this job reads.
//
// Settings and profile are deliberately handled as map[string]any rather than
// structs: a PUT must send the COMPLETE object, and a struct would silently drop
// any field added to the server since this binary was built. A partial PUT is
// what nulled profile.constraints once already.
// ---------------------------------------------------------------------------

type exercise struct {
	Name         string `json:"name"`
	Sets         int    `json:"sets"`
	Reps         string `json:"reps"`
	Key          bool   `json:"key"`
	TargetWeight string `json:"targetWeight"`
	Notes        string `json:"notes"`
	Rest         int    `json:"rest"`
}

type day struct {
	ID        string     `json:"id"`
	Label     string     `json:"label"`
	Focus     string     `json:"focus"`
	Color     string     `json:"color"`
	Exercises []exercise `json:"exercises"`
}

type program struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Author    string `json:"author"`
	CreatedAt string `json:"createdAt"`
	CoachNote string `json:"coachNote"`
	Warmup    []step `json:"warmup"`
	Cooldown  []step `json:"cooldown"`
	Days      []day  `json:"days"`
}

type step struct {
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

type sessionExercise struct {
	Name          string  `json:"name"`
	SetsPlanned   int     `json:"setsPlanned"`
	SetsCompleted int     `json:"setsCompleted"`
	Weight        float64 `json:"weight"`
	Unit          string  `json:"unit"`
}

type session struct {
	ID           string            `json:"id"`
	Date         string            `json:"date"`
	DayID        string            `json:"dayId"`
	RPE          int               `json:"rpe"`
	Note         string            `json:"note"`
	Activity     string            `json:"activity"`
	Distance     float64           `json:"distance"`
	DistanceUnit string            `json:"distanceUnit"`
	Exercises    []sessionExercise `json:"exercises"`
}

type profile struct {
	Goals       string   `json:"goals"`
	Experience  string   `json:"experience"`
	Equipment   []string `json:"equipment"`
	Injuries    []string `json:"injuries"`
	Constraints []string `json:"constraints"`
	Preferences string   `json:"preferences"`
	Notes       string   `json:"notes"`
}

// ---------------------------------------------------------------------------
// probar HTTP helpers
// ---------------------------------------------------------------------------

var httpClient = &http.Client{Timeout: 30 * time.Second}

func (c config) getJSON(path string, out any) error {
	resp, err := httpClient.Get(c.probarURL + path)
	if err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("GET %s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("GET %s: decode: %w", path, err)
	}
	return nil
}

func (c config) writeJSON(method, path string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("%s %s: encode: %w", method, path, err)
	}
	req, err := http.NewRequest(method, c.probarURL+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.writeToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.writeToken)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ---------------------------------------------------------------------------
// Messages API — hand-rolled wire types, only what this job sends and reads.
// ---------------------------------------------------------------------------

type claudeRequest struct {
	Model        string        `json:"model"`
	MaxTokens    int           `json:"max_tokens"`
	System       string        `json:"system,omitempty"`
	Messages     []claudeTurn  `json:"messages"`
	OutputConfig *outputConfig `json:"output_config,omitempty"`
}

type claudeTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type outputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type claudeResponse struct {
	StopReason  string `json:"stop_reason"`
	StopDetails *struct {
		Category    string `json:"category"`
		Explanation string `json:"explanation"`
	} `json:"stop_details"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

// ask sends one non-streaming Messages request and returns the concatenated text.
//
// Thinking is deliberately not configured: on claude-sonnet-5-5 omitting the field
// runs adaptive thinking, and {"type":"disabled"} is rejected with a 400. Effort is
// the only depth control, so it is the only one sent. temperature/top_p/top_k are
// never sent — newer API versions reject them outright.
func (c config) ask(system, user, effort string, maxTokens int) (string, error) {
	payload := claudeRequest{
		Model:     c.model,
		MaxTokens: maxTokens,
		System:    system,
		Messages:  []claudeTurn{{Role: "user", Content: user}},
	}
	if effort != "" {
		payload.OutputConfig = &outputConfig{Effort: effort}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode request: %w", err)
	}
	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("anthropic-version", c.apiVersion)

	// Generous: a high-effort run with adaptive thinking can take minutes, and this
	// is a batch job with nobody waiting on it.
	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("messages request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("messages API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var out claudeResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	log.Printf("  tokens: %d in, %d out", out.Usage.InputTokens, out.Usage.OutputTokens)

	// A refusal is an HTTP 200 with empty-ish content, so it has to be checked
	// before reading the text or it looks like an empty reply.
	if out.StopReason == "refusal" {
		cat := "unspecified"
		if out.StopDetails != nil && out.StopDetails.Category != "" {
			cat = out.StopDetails.Category
		}
		return "", fmt.Errorf("model declined the request (category %s)", cat)
	}
	if out.StopReason == "max_tokens" {
		return "", fmt.Errorf("response hit max_tokens (%d) and is truncated", maxTokens)
	}

	var sb strings.Builder
	for _, block := range out.Content {
		if block.Type == "text" {
			sb.WriteString(block.Text)
		}
	}
	text := strings.TrimSpace(sb.String())
	if text == "" {
		return "", errors.New("model returned no text content")
	}
	return text, nil
}

// ---------------------------------------------------------------------------
// Payload shaping — the token optimization lives here.
// ---------------------------------------------------------------------------

// compactSessions renders the log as one line per session instead of raw JSON.
// The full /api/sessions payload is ~44KB and mostly punctuation and repeated
// keys; this is the same information in roughly an eighth of the tokens, in the
// shape the coach actually reasons over.
func compactSessions(sessions []session, limit int) string {
	if len(sessions) > limit {
		sessions = sessions[len(sessions)-limit:]
	}
	var sb strings.Builder
	sb.WriteString("date       day  sets   rpe  swim   note\n")
	for _, s := range sessions {
		done, planned := 0, 0
		for _, e := range s.Exercises {
			done += e.SetsCompleted
			planned += e.SetsPlanned
		}
		rpe := "-"
		if s.RPE > 0 {
			rpe = strconv.Itoa(s.RPE)
		}
		swim := "-"
		if s.Distance > 0 {
			swim = fmt.Sprintf("%.0f%s", s.Distance, orDefault(s.DistanceUnit, "yd"))
		}
		fmt.Fprintf(&sb, "%-10s %-4s %2d/%-3d %-4s %-6s %s\n",
			s.Date, s.DayID, done, planned, rpe, swim, strings.TrimSpace(s.Note))
	}
	return sb.String()
}

// compactWeights lists, per exercise, the weights actually logged over time. This
// is what the progression rules need and it does not survive the session table.
func compactWeights(sessions []session) string {
	order := []string{}
	byName := map[string][]string{}
	for _, s := range sessions {
		for _, e := range s.Exercises {
			if e.Weight <= 0 {
				continue
			}
			if _, seen := byName[e.Name]; !seen {
				order = append(order, e.Name)
			}
			byName[e.Name] = append(byName[e.Name],
				fmt.Sprintf("%s:%.4g%s(%d/%d)", s.Date, e.Weight, e.Unit, e.SetsCompleted, e.SetsPlanned))
		}
	}
	var sb strings.Builder
	for _, name := range order {
		fmt.Fprintf(&sb, "%s — %s\n", name, strings.Join(byName[name], ", "))
	}
	return sb.String()
}

// describeProgram renders one program's prescription compactly. Only the ACTIVE
// program is ever sent: the library is ~44KB because every block is kept as
// history, and the coach needs the current prescription, not all six.
//
// full controls whether the warm-up and cool-down are included. Triage does not
// need them and they are not free, but reprogram does: the coach is told to
// carry warmup, cooldown, rest and colour forward unchanged, and it cannot carry
// forward what it was never shown. Leaving them out of this string is what made
// an earlier run invent four plausible replacements for a six-item warm-up and
// state in its own coachNote that the real ones "weren't visible to me".
func describeProgram(p program, full bool) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s (id %s, created %s)\n", p.Name, p.ID, p.CreatedAt)
	for _, d := range p.Days {
		fmt.Fprintf(&sb, "\n[day id %s — keep this id] %s (%s)", d.ID, d.Label, d.Focus)
		if full && d.Color != "" {
			fmt.Fprintf(&sb, " [color %s — keep]", d.Color)
		}
		sb.WriteString("\n")
		for _, e := range d.Exercises {
			star := ""
			if e.Key {
				star = " [KEY]"
			}
			fmt.Fprintf(&sb, "  %s %dx%s %s", e.Name, e.Sets, e.Reps, e.TargetWeight)
			if full && e.Rest > 0 {
				fmt.Fprintf(&sb, " rest %ds", e.Rest)
			}
			fmt.Fprintf(&sb, "%s\n", star)
		}
	}
	if !full {
		return sb.String()
	}
	writeSteps := func(heading string, steps []step) {
		if len(steps) == 0 {
			return
		}
		fmt.Fprintf(&sb, "\n%s — reuse these exactly unless the log justifies a change:\n", heading)
		for _, s := range steps {
			fmt.Fprintf(&sb, "  %s — %s\n", s.Name, s.Detail)
		}
	}
	writeSteps("Warm-up", p.Warmup)
	writeSteps("Cool-down", p.Cooldown)
	return sb.String()
}

func describeProfile(p profile) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Goals: %s\n", p.Goals)
	fmt.Fprintf(&sb, "Experience: %s\n", p.Experience)
	fmt.Fprintf(&sb, "Equipment: %s\n", strings.Join(p.Equipment, ", "))
	fmt.Fprintf(&sb, "Injuries: %s\n", strings.Join(p.Injuries, " | "))
	sb.WriteString("HARD CONSTRAINTS (never violate):\n")
	for _, c := range p.Constraints {
		fmt.Fprintf(&sb, "  - %s\n", c)
	}
	fmt.Fprintf(&sb, "Preferences: %s\n", p.Preferences)
	fmt.Fprintf(&sb, "Notes: %s\n", p.Notes)
	return sb.String()
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// ---------------------------------------------------------------------------
// Tier 2 — triage
// ---------------------------------------------------------------------------

const triageSystem = `You are triaging one logged workout for a strength athlete, on behalf of their coach.

You are NOT programming anything. Decide only whether something needs attention
before the next scheduled block, and reply in this exact shape:

VERDICT: ok|note|urgent
<one or two sentences of reasoning>

Use urgent when the note reports pain, discomfort in a joint, or a new symptom —
especially somewhere not already listed under injuries — or when a prescribed
movement was skipped and the note says why. A new pain complaint outranks every
progression consideration.
Use note for something worth recording but not worth changing the program over:
a missed set from time pressure, fatigue, a schedule complaint.
Use ok when nothing stands out. Most days are ok, and that is a success.`

func triage(c config, todays []session, active program, prof profile) (string, string, error) {
	var sb strings.Builder
	sb.WriteString("TODAY'S SESSION(S):\n")
	sb.WriteString(compactSessions(todays, len(todays)))
	sb.WriteString("\nCURRENT PRESCRIPTION:\n")
	sb.WriteString(describeProgram(active, false))
	sb.WriteString("\nATHLETE:\n")
	sb.WriteString(describeProfile(prof))

	// Low effort: a narrow, well-specified classification against a stated rubric.
	text, err := c.ask(triageSystem, sb.String(), "low", 2000)
	if err != nil {
		return "", "", err
	}

	verdict := "note" // fail toward attention, never toward silence
	firstLine := text
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		firstLine = text[:i]
	}
	if _, after, ok := strings.Cut(firstLine, "VERDICT:"); ok {
		switch v := strings.ToLower(strings.TrimSpace(after)); v {
		case "ok", "note", "urgent":
			verdict = v
		}
	}
	return verdict, text, nil
}

// ---------------------------------------------------------------------------
// Tier 3 — reprogram
// ---------------------------------------------------------------------------

const reprogramSuffix = `

---
OUTPUT CONTRACT — this run is unattended, so there is nobody to clean up prose.

Reply with ONE valid JSON object and nothing else: no preamble, no explanation,
no markdown code fence. It must match the Program schema in the prompt above.
Put everything you would have said to the athlete into coachNote.`

func reprogram(c config, promptMD string, all []session, active program, prof profile, triageNote string) (string, error) {
	var sb strings.Builder
	sb.WriteString("ATHLETE PROFILE:\n")
	sb.WriteString(describeProfile(prof))
	sb.WriteString("\nACTIVE PROGRAM (the one to supersede):\n")
	sb.WriteString(describeProgram(active, true))
	sb.WriteString("\nSESSION LOG (most recent last; read every note before any number):\n")
	sb.WriteString(compactSessions(all, 40))
	sb.WriteString("\nLOGGED WEIGHTS PER EXERCISE:\n")
	sb.WriteString(compactWeights(all))
	if triageNote != "" {
		sb.WriteString("\nTODAY'S TRIAGE FLAGGED THIS — it is why this run is happening early:\n")
		sb.WriteString(triageNote)
		sb.WriteString("\n")
	}

	text, err := c.ask(promptMD+reprogramSuffix, sb.String(), "high", 24000)
	if err != nil {
		return "", err
	}
	return extractJSON(text), nil
}

// extractJSON tolerates the model wrapping its answer in a fence despite being
// told not to, and trims any stray prose around the object.
func extractJSON(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "```") {
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
		if i := strings.LastIndex(text, "```"); i >= 0 {
			text = text[:i]
		}
		text = strings.TrimSpace(text)
	}
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start >= 0 && end > start {
		return text[start : end+1]
	}
	return text
}

// ---------------------------------------------------------------------------
// Publishing — propose, never activate
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Carry-forward guard
// ---------------------------------------------------------------------------

func listLen(v any) int {
	l, _ := v.([]any)
	return len(l)
}

// carryForward repairs a proposed block against the program it replaces.
//
// PROMPT.md tells the coach to carry warmup, cooldown, rest values and day
// colours forward unchanged when the log gives no reason to change them. The
// first run under that rule complied by leaving those fields out altogether,
// which is worse than rewriting them: both write paths take the object as
// given, so an absent key becomes a zero value and a block whose own note says
// it is holding steady ships with no warmup, no cooldown, and every rest reset
// to the app default. Program.Validate() requires none of those fields, so
// nothing downstream catches it either.
//
// The deeper cause is here, not in the prompt: the structs above model only the
// fields the coach reasons about, so describeProgram never showed the model a
// warmup, a rest or a colour to begin with. It could not carry forward what it
// was never given. Until those are part of the prompt, fill them back in from
// the raw active program and say exactly what was filled.
//
// Day IDs get stricter treatment because sessions reference them by dayId: a
// silent renumbering (1,2,3,4 -> D1,D2,D3,D4) splits every future session into
// a different ID space from the whole logged history, which breaks the
// same-prescription comparison the tiering exists to protect.
func carryForward(blockJSON string, activeRaw map[string]any) (string, []string, error) {
	var block map[string]any
	if err := json.Unmarshal([]byte(blockJSON), &block); err != nil {
		return "", nil, fmt.Errorf("model did not return valid JSON: %w", err)
	}

	blockDays, _ := block["days"].([]any)
	if len(blockDays) == 0 {
		return "", nil, errors.New("proposed block has no days array; not a program")
	}
	activeDays, _ := activeRaw["days"].([]any)

	var fixes []string

	// Warm-up and cool-down are presentation, not programming. An unattended run
	// has no reason to touch either, and the run that did quietly dropped Cat-Cow
	// and the band shoulder pass-through from the warm-up of someone with a
	// flexion-intolerant disk and a symptomatic shoulder. Restore them whether
	// they were omitted or rewritten; changing them is an interactive decision.
	for _, k := range []string{"warmup", "cooldown"} {
		if listLen(activeRaw[k]) == 0 {
			continue
		}
		switch {
		case listLen(block[k]) == 0:
			block[k] = activeRaw[k]
			fixes = append(fixes, fmt.Sprintf("%s was missing — restored the active block's %d item(s)", k, listLen(activeRaw[k])))
		case !sameSteps(block[k], activeRaw[k]):
			fixes = append(fixes, fmt.Sprintf("%s was rewritten (%d item(s) proposed) — restored the active block's %d", k, listLen(block[k]), listLen(activeRaw[k])))
			block[k] = activeRaw[k]
		}
	}

	// Day ids must match the active program's, in order: sessions reference days
	// by dayId, so a rename splits every future session off from the logged
	// history and breaks the same-prescription comparison the tiering protects.
	if len(activeDays) > 0 {
		var wantIDs, gotIDs []string
		for _, d := range activeDays {
			m, _ := d.(map[string]any)
			s, _ := m["id"].(string)
			wantIDs = append(wantIDs, s)
		}
		for _, d := range blockDays {
			m, _ := d.(map[string]any)
			s, _ := m["id"].(string)
			gotIDs = append(gotIDs, s)
		}
		if strings.Join(wantIDs, ",") != strings.Join(gotIDs, ",") {
			if len(wantIDs) != len(gotIDs) {
				// A different number of days is a structural change, not a slip.
				// Refuse rather than guess at the mapping; a restructure should
				// go through an interactive run where it can be argued.
				return "", nil, fmt.Errorf("proposed block changes the day count (%d -> %d) and renames the day ids (%s -> %s); refusing to propose it",
					len(wantIDs), len(gotIDs), strings.Join(wantIDs, ","), strings.Join(gotIDs, ","))
			}
			for i, d := range blockDays {
				m, _ := d.(map[string]any)
				m["id"] = wantIDs[i]
			}
			fixes = append(fixes, fmt.Sprintf("day ids were renamed (%s) — restored to the active block's (%s), because sessions reference them by dayId",
				strings.Join(gotIDs, ","), strings.Join(wantIDs, ",")))
		}
	}

	for i, d := range blockDays {
		bd, _ := d.(map[string]any)
		if bd == nil {
			continue
		}
		var ad map[string]any
		if i < len(activeDays) {
			ad, _ = activeDays[i].(map[string]any)
		}
		if ad == nil {
			continue
		}

		// Colour is pure presentation; treat it like warm-up.
		src, _ := ad["color"].(string)
		got, _ := bd["color"].(string)
		if src != "" && got != src {
			bd["color"] = src
			if got == "" {
				fixes = append(fixes, fmt.Sprintf("day %v colour was missing — restored %s", bd["id"], src))
			} else {
				fixes = append(fixes, fmt.Sprintf("day %v colour was changed (%s) — restored %s", bd["id"], got, src))
			}
		}

		// Rest, matched by name, preferring the same day over the rest of the
		// block. Unlike warm-up this IS a programming lever - 180s on a heavy
		// rack pull is a defensible opinion - so a changed value is reported and
		// left alone, while a missing one is filled in.
		rest := map[string]any{}
		for _, ae := range exercisesOf(ad) {
			if n, _ := ae["name"].(string); n != "" && ae["rest"] != nil {
				rest[n] = ae["rest"]
			}
		}
		for _, other := range activeDays {
			om, _ := other.(map[string]any)
			for _, ae := range exercisesOf(om) {
				n, _ := ae["name"].(string)
				if n == "" || ae["rest"] == nil {
					continue
				}
				if _, seen := rest[n]; !seen {
					rest[n] = ae["rest"]
				}
			}
		}

		filled, drifted := 0, 0
		for _, be := range exercisesOf(bd) {
			n, _ := be["name"].(string)
			want, ok := rest[n]
			if !ok {
				continue
			}
			if be["rest"] == nil {
				be["rest"] = want
				filled++
				continue
			}
			if fmt.Sprint(be["rest"]) != fmt.Sprint(want) {
				drifted++
			}
		}
		if filled > 0 {
			fixes = append(fixes, fmt.Sprintf("day %v: rest was missing on %d exercise(s) — restored from the active block", bd["id"], filled))
		}
		if drifted > 0 {
			fixes = append(fixes, fmt.Sprintf("day %v: rest differs from the active block on %d exercise(s) — left as proposed, check the coachNote says why", bd["id"], drifted))
		}
	}

	out, err := json.Marshal(block)
	if err != nil {
		return "", nil, fmt.Errorf("re-encode repaired block: %w", err)
	}
	return string(out), fixes, nil
}

// sameSteps compares two warm-up or cool-down lists by name and detail.
func sameSteps(a, b any) bool {
	al, _ := a.([]any)
	bl, _ := b.([]any)
	if len(al) != len(bl) {
		return false
	}
	for i := range al {
		am, _ := al[i].(map[string]any)
		bm, _ := bl[i].(map[string]any)
		an, _ := am["name"].(string)
		bn, _ := bm["name"].(string)
		ad, _ := am["detail"].(string)
		bdet, _ := bm["detail"].(string)
		if an != bn || ad != bdet {
			return false
		}
	}
	return true
}

func exercisesOf(d map[string]any) []map[string]any {
	raw, _ := d["exercises"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, e := range raw {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func propose(c config, blockJSON string) (string, error) {
	var block map[string]any
	if err := json.Unmarshal([]byte(blockJSON), &block); err != nil {
		return "", fmt.Errorf("model did not return valid JSON: %w", err)
	}
	// The server validates the rest; this catches the case where the model
	// returned something JSON-shaped but not a program.
	if _, ok := block["days"]; !ok {
		return "", errors.New("model output has no days array; not a program")
	}
	block["author"] = "coach"

	var created struct {
		ID string `json:"id"`
	}
	if err := c.writeJSON(http.MethodPost, "/api/programs", block, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", errors.New("server accepted the program but returned no id")
	}
	log.Printf("  uploaded program %s", created.ID)

	// Complete object, as a map, so fields this binary does not know about
	// survive the round trip.
	var settings map[string]any
	if err := c.getJSON("/api/settings", &settings); err != nil {
		return "", err
	}
	settings["proposedProgramId"] = created.ID
	// activeProgramId is deliberately untouched. The athlete taps Accept.
	if err := c.writeJSON(http.MethodPut, "/api/settings", settings, nil); err != nil {
		return created.ID, fmt.Errorf("program %s uploaded but marking it proposed failed: %w", created.ID, err)
	}
	log.Printf("  marked %s as proposed", created.ID)
	return created.ID, nil
}

// ---------------------------------------------------------------------------

func run(c config) error {
	var (
		sessions    []session
		programsRaw []map[string]any
		settings    map[string]any
		prof        profile
	)
	if err := c.getJSON("/api/sessions", &sessions); err != nil {
		return err
	}
	if err := c.getJSON("/api/settings", &settings); err != nil {
		return err
	}

	// TIER 1 — the free gate. No model call unless something was logged today.
	today := time.Now().In(c.loc).Format("2006-01-02")
	var todays []session
	for _, s := range sessions {
		if s.Date == today {
			todays = append(todays, s)
		}
	}
	log.Printf("gate: %d session(s) logged on %s (%s)", len(todays), today, c.loc)
	if len(todays) == 0 && !c.force {
		log.Printf("nothing logged today — exiting without a model call")
		return nil
	}

	// Read the library raw as well as typed: the structs above model only the
	// fields the coach reasons about, so warmup, cooldown, rest and colour are
	// invisible to them. carryForward needs the real values to put back.
	if err := c.getJSON("/api/programs", &programsRaw); err != nil {
		return err
	}
	if err := c.getJSON("/api/profile", &prof); err != nil {
		return err
	}

	activeID, _ := settings["activeProgramId"].(string)
	var activeRaw map[string]any
	for _, p := range programsRaw {
		if id, _ := p["id"].(string); id == activeID {
			activeRaw = p
			break
		}
	}
	if activeRaw == nil {
		return fmt.Errorf("active program %q not found in the library", activeID)
	}
	var active program
	b, err := json.Marshal(activeRaw)
	if err != nil {
		return fmt.Errorf("re-encode active program: %w", err)
	}
	if err := json.Unmarshal(b, &active); err != nil {
		return fmt.Errorf("decode active program: %w", err)
	}

	// TIER 2 — triage today's work.
	verdict, reasoning := "urgent", ""
	if len(todays) > 0 {
		var err error
		verdict, reasoning, err = triage(c, todays, active, prof)
		if err != nil {
			return fmt.Errorf("triage: %w", err)
		}
		log.Printf("triage verdict: %s", strings.ToUpper(verdict))
		for _, line := range strings.Split(reasoning, "\n") {
			log.Printf("  %s", line)
		}
	}

	// Decide whether the expensive tier runs.
	ageDays := -1
	if d, err := time.ParseInLocation("2006-01-02", active.CreatedAt, c.loc); err == nil {
		ageDays = int(time.Since(d).Hours() / 24)
	}
	dueByAge := ageDays < 0 || ageDays >= c.blockAge

	switch {
	case c.force:
		log.Printf("reprogram: forced by COACH_FORCE")
	case verdict == "urgent":
		log.Printf("reprogram: triage flagged URGENT (block is %d days old, threshold %d)", ageDays, c.blockAge)
	case dueByAge:
		log.Printf("reprogram: block is %d days old (threshold %d)", ageDays, c.blockAge)
	default:
		log.Printf("no reprogram: block is %d days old (threshold %d) and triage said %s", ageDays, c.blockAge, verdict)
		return nil
	}

	promptMD, err := os.ReadFile(c.promptPath)
	if err != nil {
		return fmt.Errorf("read coaching prompt: %w", err)
	}

	flagged := ""
	if verdict == "urgent" {
		flagged = reasoning
	}
	blockJSON, err := reprogram(c, string(promptMD), sessions, active, prof, flagged)
	if err != nil {
		return fmt.Errorf("reprogram: %w", err)
	}

	// Repair what the model left out before anything else looks at the block,
	// so a dry run shows exactly what would have been uploaded.
	blockJSON, fixes, err := carryForward(blockJSON, activeRaw)
	if err != nil {
		return fmt.Errorf("carry forward: %w", err)
	}
	for _, f := range fixes {
		log.Printf("carried forward: %s", f)
	}
	if len(fixes) == 0 {
		log.Printf("carried forward: nothing to repair — the block carried everything correctly")
	}
	if c.dryRun {
		log.Printf("dry run — not writing. Proposed block:\n%s", blockJSON)
		return nil
	}

	id, err := propose(c, blockJSON)
	if err != nil {
		return err
	}
	log.Printf("done — %s is waiting for Accept on the Programs tab", id)
	return nil
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("coach: ")

	c, err := loadConfig()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if err := run(c); err != nil {
		log.Fatalf("%v", err)
	}
}
