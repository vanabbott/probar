package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// The program the proposals below are meant to replace. Mirrors the shape the
// API actually returns: warmup and cooldown as lists, rest on each exercise,
// colour on each day, and day ids that sessions reference by dayId.
const activeJSON = `{
  "id": "prog_active",
  "name": "v6",
  "createdAt": "2026-12-22",
  "warmup":   [{"name": "Bike or Row"}, {"name": "Cat-Cow"}, {"name": "Band Shoulder Pass-Through"}],
  "cooldown": [{"name": "Child's Pose"}, {"name": "Thoracic Extension over Bench"}],
  "days": [
    {"id": "1", "label": "Day 1", "color": "#4F8CFF", "exercises": [
      {"name": "Goblet Squat", "sets": 4, "reps": "8", "rest": 120, "targetWeight": "65 lb"},
      {"name": "Bird-Dog",     "sets": 3, "reps": "8/side", "rest": 45}
    ]},
    {"id": "2", "label": "Day 2", "color": "#6F5CFF", "exercises": [
      {"name": "Rear Delt Fly (machine)", "sets": 3, "reps": "15", "rest": 60, "targetWeight": "35 lb"},
      {"name": "Bird-Dog",                "sets": 3, "reps": "8/side", "rest": 45}
    ]}
  ]
}`

func mustActive(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(activeJSON), &m); err != nil {
		t.Fatalf("fixture does not parse: %v", err)
	}
	return m
}

// decode is a small helper so the assertions below read as questions about the
// repaired block rather than about interface{} plumbing.
func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("repaired block does not parse: %v", err)
	}
	return m
}

func dayByID(t *testing.T, block map[string]any, id string) map[string]any {
	t.Helper()
	days, _ := block["days"].([]any)
	for _, d := range days {
		m, _ := d.(map[string]any)
		if got, _ := m["id"].(string); got == id {
			return m
		}
	}
	t.Fatalf("no day with id %q in repaired block", id)
	return nil
}

func exerciseByName(t *testing.T, day map[string]any, name string) map[string]any {
	t.Helper()
	for _, e := range exercisesOf(day) {
		if got, _ := e["name"].(string); got == name {
			return e
		}
	}
	t.Fatalf("no exercise %q in day %v", name, day["id"])
	return nil
}

// This is the failure the guard exists for: the model held every load correctly
// but expressed "carry these forward" by leaving the fields out, which on a
// write that takes the object as given deletes them.
func TestCarryForwardRestoresOmittedFields(t *testing.T) {
	proposal := `{
      "name": "v7 Hold Steady",
      "days": [
        {"id": "1", "label": "Day 1", "exercises": [
          {"name": "Goblet Squat", "sets": 4, "reps": "8", "targetWeight": "65 lb"},
          {"name": "Bird-Dog",     "sets": 3, "reps": "8/side"}
        ]},
        {"id": "2", "label": "Day 2", "exercises": [
          {"name": "Rear Delt Fly (machine)", "sets": 3, "reps": "15", "targetWeight": "35 lb"},
          {"name": "Bird-Dog",                "sets": 3, "reps": "8/side"}
        ]}
      ]
    }`

	out, fixes, err := carryForward(proposal, mustActive(t))
	if err != nil {
		t.Fatalf("carryForward: %v", err)
	}
	if len(fixes) == 0 {
		t.Fatal("expected the guard to report what it put back, got no fixes")
	}
	block := decode(t, out)

	if got := listLen(block["warmup"]); got != 3 {
		t.Errorf("warmup = %d items, want 3 restored from the active block", got)
	}
	if got := listLen(block["cooldown"]); got != 2 {
		t.Errorf("cooldown = %d items, want 2 restored from the active block", got)
	}

	d1 := dayByID(t, block, "1")
	if got, _ := d1["color"].(string); got != "#4F8CFF" {
		t.Errorf("day 1 colour = %q, want #4F8CFF", got)
	}
	if got := exerciseByName(t, d1, "Goblet Squat")["rest"]; got != float64(120) {
		t.Errorf("goblet squat rest = %v, want 120", got)
	}
	if got := exerciseByName(t, d1, "Bird-Dog")["rest"]; got != float64(45) {
		t.Errorf("bird-dog rest = %v, want 45", got)
	}

	// The loads the model did set must survive untouched.
	if got, _ := exerciseByName(t, d1, "Goblet Squat")["targetWeight"].(string); got != "65 lb" {
		t.Errorf("goblet squat targetWeight = %q, want it left alone at 65 lb", got)
	}
}

// Sessions reference days by dayId, so a silent renumbering splits future
// sessions off from the entire logged history.
func TestCarryForwardRestoresRenamedDayIDs(t *testing.T) {
	proposal := `{
      "name": "v7",
      "days": [
        {"id": "D1", "label": "Day 1", "exercises": [{"name": "Goblet Squat", "sets": 4, "reps": "8"}]},
        {"id": "D2", "label": "Day 2", "exercises": [{"name": "Rear Delt Fly (machine)", "sets": 3, "reps": "15"}]}
      ]
    }`

	out, fixes, err := carryForward(proposal, mustActive(t))
	if err != nil {
		t.Fatalf("carryForward: %v", err)
	}
	block := decode(t, out)

	days, _ := block["days"].([]any)
	var ids []string
	for _, d := range days {
		m, _ := d.(map[string]any)
		s, _ := m["id"].(string)
		ids = append(ids, s)
	}
	if strings.Join(ids, ",") != "1,2" {
		t.Errorf("day ids = %v, want them restored to 1,2", ids)
	}

	var mentioned bool
	for _, f := range fixes {
		if strings.Contains(f, "dayId") {
			mentioned = true
		}
	}
	if !mentioned {
		t.Errorf("the id restore should say why it happened; fixes were %v", fixes)
	}
}

// A different number of days is a structural change rather than a slip, so
// there is no safe positional mapping to guess at.
func TestCarryForwardRefusesDayCountChange(t *testing.T) {
	proposal := `{
      "name": "v7 plus a core day",
      "days": [
        {"id": "D1", "exercises": [{"name": "Goblet Squat", "sets": 4, "reps": "8"}]},
        {"id": "D2", "exercises": [{"name": "Rear Delt Fly (machine)", "sets": 3, "reps": "15"}]},
        {"id": "D3", "exercises": [{"name": "Side Plank", "sets": 3, "reps": "30 sec"}]}
      ]
    }`

	if _, _, err := carryForward(proposal, mustActive(t)); err == nil {
		t.Fatal("expected a refusal when the day count and the ids both change")
	}
}

// A block that already carries everything should pass through untouched, so the
// guard never becomes a source of churn itself.
func TestCarryForwardLeavesCompleteBlockAlone(t *testing.T) {
	out, fixes, err := carryForward(activeJSON, mustActive(t))
	if err != nil {
		t.Fatalf("carryForward: %v", err)
	}
	if len(fixes) != 0 {
		t.Errorf("expected no fixes for an already-complete block, got %v", fixes)
	}

	block := decode(t, out)
	d1 := dayByID(t, block, "1")
	if got := exerciseByName(t, d1, "Goblet Squat")["rest"]; got != float64(120) {
		t.Errorf("rest = %v, want the original 120", got)
	}
	if got := listLen(block["warmup"]); got != 3 {
		t.Errorf("warmup = %d items, want the original 3", got)
	}
}

func TestCarryForwardRejectsNonPrograms(t *testing.T) {
	for _, tc := range []struct{ name, in string }{
		{"not json", "sorry, I cannot help with that"},
		{"no days", `{"name": "v7", "coachNote": "all done"}`},
		{"empty days", `{"name": "v7", "days": []}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := carryForward(tc.in, mustActive(t)); err == nil {
				t.Errorf("expected an error for %s", tc.name)
			}
		})
	}
}

// The second failure shape: nothing omitted, but warm-up, cool-down and colours
// invented wholesale because the model was never shown the real ones. The guard
// restores them regardless of why they differ.
func TestCarryForwardRestoresRewrittenPresentation(t *testing.T) {
	proposal := `{
      "name": "v7",
      "warmup":   [{"name": "Easy Bike or Erg"}, {"name": "Glute Bridge"}],
      "cooldown": [{"name": "Figure-4 Glute Stretch"}],
      "days": [
        {"id": "1", "color": "#FF8A4F", "exercises": [{"name": "Goblet Squat", "sets": 4, "reps": "8", "rest": 120}]},
        {"id": "2", "color": "#34C77B", "exercises": [{"name": "Rear Delt Fly (machine)", "sets": 3, "reps": "15", "rest": 60}]}
      ]
    }`

	out, fixes, err := carryForward(proposal, mustActive(t))
	if err != nil {
		t.Fatalf("carryForward: %v", err)
	}
	block := decode(t, out)

	if got := listLen(block["warmup"]); got != 3 {
		t.Errorf("warmup = %d items, want the active block's 3 restored", got)
	}
	if got := listLen(block["cooldown"]); got != 2 {
		t.Errorf("cooldown = %d items, want the active block's 2 restored", got)
	}
	first, _ := block["warmup"].([]any)[1].(map[string]any)
	if n, _ := first["name"].(string); n != "Cat-Cow" {
		t.Errorf("warmup[1] = %q, want Cat-Cow back", n)
	}
	if got, _ := dayByID(t, block, "1")["color"].(string); got != "#4F8CFF" {
		t.Errorf("day 1 colour = %q, want #4F8CFF restored", got)
	}
	if got, _ := dayByID(t, block, "2")["color"].(string); got != "#6F5CFF" {
		t.Errorf("day 2 colour = %q, want #6F5CFF restored", got)
	}

	var saidRewritten bool
	for _, f := range fixes {
		if strings.Contains(f, "rewritten") {
			saidRewritten = true
		}
	}
	if !saidRewritten {
		t.Errorf("a rewrite should be reported as such; fixes were %v", fixes)
	}
}

// Rest is a real programming lever, so a changed value is reported rather than
// reverted - the coach is allowed to lengthen rest on a heavy pull and say why.
func TestCarryForwardReportsRestDriftWithoutReverting(t *testing.T) {
	proposal := `{
      "name": "v7",
      "warmup":   [{"name": "Bike or Row"}, {"name": "Cat-Cow"}, {"name": "Band Shoulder Pass-Through"}],
      "cooldown": [{"name": "Child's Pose"}, {"name": "Thoracic Extension over Bench"}],
      "days": [
        {"id": "1", "color": "#4F8CFF", "exercises": [
          {"name": "Goblet Squat", "sets": 4, "reps": "8", "rest": 180},
          {"name": "Bird-Dog",     "sets": 3, "reps": "8/side", "rest": 45}
        ]},
        {"id": "2", "color": "#6F5CFF", "exercises": [
          {"name": "Rear Delt Fly (machine)", "sets": 3, "reps": "15", "rest": 60},
          {"name": "Bird-Dog",                "sets": 3, "reps": "8/side", "rest": 45}
        ]}
      ]
    }`

	out, fixes, err := carryForward(proposal, mustActive(t))
	if err != nil {
		t.Fatalf("carryForward: %v", err)
	}
	block := decode(t, out)

	if got := exerciseByName(t, dayByID(t, block, "1"), "Goblet Squat")["rest"]; got != float64(180) {
		t.Errorf("rest = %v, want the proposed 180 left alone", got)
	}
	var reported bool
	for _, f := range fixes {
		if strings.Contains(f, "rest differs") {
			reported = true
		}
	}
	if !reported {
		t.Errorf("rest drift should be reported; fixes were %v", fixes)
	}
}
