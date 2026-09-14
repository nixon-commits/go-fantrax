package auth_client

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// loadStandingsFixture decodes a captured getStandings response from testdata.
func loadStandingsFixture(t *testing.T, name string) *StandingsResponse {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	var resp StandingsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal fixture %s: %v", name, err)
	}
	return &resp
}

func date(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// The PLAYOFFS view carries each round twice: playoffTree.rounds gives the
// weekly period number ("23 (Sep 7 - Sep 13)") and the pairings, and the
// "Playoffs - Round N" tables give the full dated range. A round must carry
// both, so callers can key it on the same weekly axis as regular-season
// periods and know its calendar bounds without guessing the year.
func TestProcessPlayoffs_RoundsCarryPeriodAndDates(t *testing.T) {
	resp := loadStandingsFixture(t, "standings_playoffs_2026-09-14.json")

	b, err := ProcessPlayoffs(resp)
	if err != nil {
		t.Fatalf("ProcessPlayoffs: %v", err)
	}
	if len(b.Rounds) != 3 {
		t.Fatalf("rounds = %d, want 3", len(b.Rounds))
	}
	want := []struct {
		number, period int
		caption        string
		start, end     time.Time
	}{
		{1, 23, "Round 1", date(2026, time.September, 7), date(2026, time.September, 13)},
		{2, 24, "Round 2", date(2026, time.September, 14), date(2026, time.September, 20)},
		{3, 25, "Final Round", date(2026, time.September, 21), date(2026, time.September, 27)},
	}
	for i, w := range want {
		r := b.Rounds[i]
		if r.Number != w.number || r.ScoringPeriod != w.period || r.Caption != w.caption {
			t.Errorf("round %d = {Number %d, ScoringPeriod %d, Caption %q}, want {%d, %d, %q}",
				i, r.Number, r.ScoringPeriod, r.Caption, w.number, w.period, w.caption)
		}
		if !r.StartDate.Equal(w.start) || !r.EndDate.Equal(w.end) {
			t.Errorf("round %d dates = %s..%s, want %s..%s", i,
				r.StartDate.Format("2006-01-02"), r.EndDate.Format("2006-01-02"),
				w.start.Format("2006-01-02"), w.end.Format("2006-01-02"))
		}
	}
}

// A bye and an undecided seed are structural facts about the bracket, not
// teams. They must be distinguishable from a real team by type, so no caller
// has to compare ids against "-1" or "S#1".
func TestProcessPlayoffs_SlotsDistinguishByeSeedAndTeam(t *testing.T) {
	b, err := ProcessPlayoffs(loadStandingsFixture(t, "standings_playoffs_2026-09-14.json"))
	if err != nil {
		t.Fatal(err)
	}
	r1 := b.Rounds[0]
	if len(r1.Matchups) != 4 {
		t.Fatalf("round 1 matchups = %d, want 4", len(r1.Matchups))
	}
	bye := r1.Matchups[0]
	if bye.Away.Kind != PlayoffSlotBye {
		t.Errorf("round 1 matchup 0 away kind = %v, want bye", bye.Away.Kind)
	}
	if bye.Home.Kind != PlayoffSlotTeam || bye.Home.TeamID != "kafk9c34mj203yvz" || bye.Home.TeamName != "Pfaadt Wood Kings" {
		t.Errorf("round 1 matchup 0 home = %+v, want team Pfaadt Wood Kings", bye.Home)
	}
	final := b.Rounds[2].Matchups[0]
	if final.Away.Kind != PlayoffSlotSeed || final.Away.Seed != 2 {
		t.Errorf("final away = %+v, want seed 2", final.Away)
	}
	if final.Home.Kind != PlayoffSlotSeed || final.Home.Seed != 1 {
		t.Errorf("final home = %+v, want seed 1", final.Home)
	}
}

// Scores: a played matchup carries both totals; a bye or a not-yet-drawn
// pairing carries none; a live round reports "0" and counts as scored so a
// caller never mistakes "in progress" for "not drawn".
func TestProcessPlayoffs_ScoresAndScoredFlag(t *testing.T) {
	b, err := ProcessPlayoffs(loadStandingsFixture(t, "standings_playoffs_2026-09-14.json"))
	if err != nil {
		t.Fatal(err)
	}
	played := b.Rounds[0].Matchups[1]
	if !played.Scored || played.AwayScore != 515 || played.HomeScore != 605 {
		t.Errorf("round 1 matchup 1 = scored %v %v-%v, want scored 515-605", played.Scored, played.AwayScore, played.HomeScore)
	}
	if played.Away.TeamID != "a2u7l4hwmj203yvz" || played.Home.TeamID != "r531qsi8mj203yvz" {
		t.Errorf("round 1 matchup 1 teams = %s @ %s", played.Away.TeamID, played.Home.TeamID)
	}
	if b.Rounds[0].Matchups[0].Scored {
		t.Errorf("bye matchup reported as scored")
	}
	live := b.Rounds[1].Matchups[0]
	if !live.Scored || live.AwayScore != 0 || live.HomeScore != 0 {
		t.Errorf("live round 2 matchup = %+v, want scored 0-0", live)
	}
	if b.Rounds[2].Matchups[0].Scored {
		t.Errorf("undrawn final reported as scored")
	}
}

// Fantrax fills champion with the literal placeholder "Champion" until the
// final is decided. That must read as undecided, never as a team named
// "Champion".
func TestProcessPlayoffs_ChampionUndecidedWhilePlaceholder(t *testing.T) {
	b, err := ProcessPlayoffs(loadStandingsFixture(t, "standings_playoffs_2026-09-14.json"))
	if err != nil {
		t.Fatal(err)
	}
	if b.Champion != nil {
		t.Errorf("champion = %+v, want nil (undecided)", b.Champion)
	}
	if b.ChampionLabel != "Champion" {
		t.Errorf("champion label = %q, want the raw placeholder", b.ChampionLabel)
	}
}

// Once decided, champion is a team name; resolve it to the team id through
// the response's own fantasyTeamInfo map so callers get an id, not a string.
func TestProcessPlayoffs_ChampionResolvesToTeamByName(t *testing.T) {
	resp := loadStandingsFixture(t, "standings_playoffs_2026-09-14.json")
	resp.Responses[0].Data.PlayoffTree.Champion = "jimmydyl"
	b, err := ProcessPlayoffs(resp)
	if err != nil {
		t.Fatal(err)
	}
	if b.Champion == nil || b.Champion.Kind != PlayoffSlotTeam || b.Champion.TeamID != "r531qsi8mj203yvz" {
		t.Errorf("champion = %+v, want team r531qsi8mj203yvz", b.Champion)
	}
}

// Every other standings view omits playoffTree. Processing one as a bracket
// must fail loudly rather than return an empty bracket that reads as "no
// playoffs configured".
func TestProcessPlayoffs_NonPlayoffViewIsAnError(t *testing.T) {
	_, err := ProcessPlayoffs(loadStandingsFixture(t, "standings_schedule_2026-09-14.json"))
	if err == nil {
		t.Fatal("expected an error for a SCHEDULE response, got nil")
	}
	if !strings.Contains(err.Error(), "SCHEDULE") {
		t.Errorf("error %q should name the view that was returned", err)
	}
}

// fixtureTransport serves one captured response for every request and keeps
// the last request body so a test can assert on what was sent.
type fixtureTransport struct {
	fixture  string
	lastBody []byte
}

func (f *fixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		f.lastBody, _ = io.ReadAll(req.Body)
	}
	raw, err := os.ReadFile(filepath.Join("testdata", f.fixture))
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
		Request:    req,
	}, nil
}

// GetPlayoffBracket must ask for the PLAYOFFS view explicitly — the default
// view carries no playoffTree — and hand the reply to ProcessPlayoffs.
func TestGetPlayoffBracket_RequestsPlayoffsViewForTheLeague(t *testing.T) {
	// Do resolves a session through GetCookies, which honors FANTRAX_COOKIES
	// before the cookie cache or the browser; a placeholder keeps the test
	// hermetic without touching either.
	t.Setenv("FANTRAX_COOKIES", "JSESSIONID=test")
	ft := &fixtureTransport{fixture: "standings_playoffs_2026-09-14.json"}
	c := &Client{LeagueID: "epsb8xzlmj203yrx", Client: http.Client{Transport: ft}}

	b, err := c.GetPlayoffBracket()
	if err != nil {
		t.Fatalf("GetPlayoffBracket: %v", err)
	}
	if len(b.Rounds) != 3 {
		t.Errorf("rounds = %d, want 3", len(b.Rounds))
	}

	var sent struct {
		Msgs []struct {
			Method string            `json:"method"`
			Data   map[string]string `json:"data"`
		} `json:"msgs"`
	}
	if err := json.Unmarshal(ft.lastBody, &sent); err != nil {
		t.Fatalf("request body is not the /fxpa/req envelope: %v\n%s", err, ft.lastBody)
	}
	if len(sent.Msgs) != 1 || sent.Msgs[0].Method != "getStandings" {
		t.Fatalf("sent %+v, want one getStandings message", sent.Msgs)
	}
	if got := sent.Msgs[0].Data["view"]; got != string(StandingsViewPlayoffs) {
		t.Errorf("view = %q, want %q", got, StandingsViewPlayoffs)
	}
	if got := sent.Msgs[0].Data["leagueId"]; got != "epsb8xzlmj203yrx" {
		t.Errorf("leagueId = %q, want the client's league", got)
	}
}

// A league without playoffs must be recognisable by the caller as "no
// bracket", distinct from a transport or decode failure, so the sentinel is
// exported and wrapped rather than a bare string.
func TestProcessPlayoffs_NoTreeIsTheExportedSentinel(t *testing.T) {
	_, err := ProcessPlayoffs(loadStandingsFixture(t, "standings_schedule_2026-09-14.json"))
	if !errors.Is(err, ErrNoPlayoffTree) {
		t.Fatalf("err = %v, want errors.Is(err, ErrNoPlayoffTree)", err)
	}
}
