package auth_client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// PlayoffTree is the raw bracket Fantrax returns under data.playoffTree for
// getStandings view=PLAYOFFS. Scores are strings: "" before a round is played,
// "0" once it is live, a number once it has scored.
type PlayoffTree struct {
	Rounds   []PlayoffTreeRound `json:"rounds"`
	Champion string             `json:"champion"`
}

// PlayoffTreeRound is one raw round. SubCaption carries the weekly scoring
// period number and an undated range, e.g. "23 (Sep 7 - Sep 13)".
type PlayoffTreeRound struct {
	PlayoffList []PlayoffTreeMatch `json:"playoffList"`
	Caption     string             `json:"caption"`
	SubCaption  string             `json:"subCaption"`
}

// PlayoffTreeMatch is one raw pairing. A bye is awayId "-1"; an undecided
// slot in a later round is a seed placeholder such as "S#1".
type PlayoffTreeMatch struct {
	HomeScore    string `json:"homeScore"`
	AwayScore    string `json:"awayScore"`
	AwayTeamName string `json:"awayTeamName"`
	AwayID       string `json:"awayId"`
	HomeTeamName string `json:"homeTeamName"`
	HomeID       string `json:"homeId"`
}

// PlayoffSlotKind says what occupies one side of a playoff pairing.
type PlayoffSlotKind int

const (
	// PlayoffSlotTeam is a real fantasy team.
	PlayoffSlotTeam PlayoffSlotKind = iota
	// PlayoffSlotBye is the empty side of a bye (Fantrax awayId "-1").
	PlayoffSlotBye
	// PlayoffSlotSeed is a placeholder for a seed not yet resolved to a team
	// (Fantrax id "S#1", "S#2", ...).
	PlayoffSlotSeed
)

// String renders the kind for test failures and logs.
func (k PlayoffSlotKind) String() string {
	switch k {
	case PlayoffSlotTeam:
		return "team"
	case PlayoffSlotBye:
		return "bye"
	case PlayoffSlotSeed:
		return "seed"
	}
	return fmt.Sprintf("PlayoffSlotKind(%d)", int(k))
}

// PlayoffSlot is one side of a pairing. TeamID/TeamName are set for
// PlayoffSlotTeam; Seed for PlayoffSlotSeed; a bye carries neither.
type PlayoffSlot struct {
	Kind     PlayoffSlotKind
	TeamID   string
	TeamName string
	Seed     int
}

// PlayoffMatchup is one pairing. Scored is true once Fantrax reports a
// numeric score for BOTH sides — a live round reports "0"/"0" and counts as
// scored; a bye or an undrawn pairing reports "" and does not.
type PlayoffMatchup struct {
	Home      PlayoffSlot
	Away      PlayoffSlot
	HomeScore float64
	AwayScore float64
	Scored    bool
}

// PlayoffRound is one processed round of the bracket.
type PlayoffRound struct {
	// Number is the 1-based round index in bracket order.
	Number int
	// Caption is Fantrax's label ("Round 1", "Final Round").
	Caption string
	// ScoringPeriod is the WEEKLY scoring period number the round is played
	// in, on the same axis as the regular-season "Scoring Period N" tables.
	ScoringPeriod int
	// StartDate and EndDate are the round's calendar bounds (UTC midnight),
	// taken from the dated "Playoffs - Round N" table subcaption. Zero when
	// the response carried no table for the round.
	StartDate time.Time
	EndDate   time.Time
	// Matchups are the round's pairings in bracket order.
	Matchups []PlayoffMatchup
}

// PlayoffBracket is the processed playoff structure.
type PlayoffBracket struct {
	Rounds []PlayoffRound
	// Champion is the winning team once the final is decided, nil until then.
	Champion *PlayoffSlot
	// ChampionLabel is the raw champion string ("Champion" while undecided).
	ChampionLabel string
}

var (
	playoffTreePeriodRe  = regexp.MustCompile(`^\s*(\d+)\s*\(`)
	playoffRoundTableRe  = regexp.MustCompile(`^Playoffs - Round (\d+)$`)
	playoffSeedRe        = regexp.MustCompile(`^S#(\d+)$`)
	playoffDateLayout    = "Mon Jan 2, 2006"
	errNoStandingsResult = fmt.Errorf("no response data found")
)

// ErrNoPlayoffTree is returned (wrapped) when a standings response carries no
// playoffTree: every view other than PLAYOFFS, and a league with no playoffs
// configured. Callers distinguish it from a fetch failure with errors.Is.
var ErrNoPlayoffTree = errors.New("no playoff tree in response")

// ProcessPlayoffs converts a getStandings view=PLAYOFFS response into a
// PlayoffBracket. It errors when the response carries no playoffTree, which is
// what every other standings view returns.
func ProcessPlayoffs(resp *StandingsResponse) (*PlayoffBracket, error) {
	if resp == nil || len(resp.Responses) == 0 {
		return nil, errNoStandingsResult
	}
	data := resp.Responses[0].Data
	if data.PlayoffTree == nil {
		return nil, fmt.Errorf("%w (view %q)", ErrNoPlayoffTree, data.DisplayedSelections.View)
	}

	// The dated bounds live on the per-round tables, keyed by round number.
	type span struct{ start, end time.Time }
	spans := map[int]span{}
	for _, tbl := range data.TableList {
		m := playoffRoundTableRe.FindStringSubmatch(tbl.Caption)
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		start, end, err := parsePlayoffDateRange(tbl.SubCaption)
		if err != nil {
			continue
		}
		spans[n] = span{start, end}
	}

	b := &PlayoffBracket{}
	for i, tr := range data.PlayoffTree.Rounds {
		r := PlayoffRound{Number: i + 1, Caption: tr.Caption}
		if m := playoffTreePeriodRe.FindStringSubmatch(tr.SubCaption); m != nil {
			r.ScoringPeriod, _ = strconv.Atoi(m[1])
		}
		if sp, ok := spans[i+1]; ok {
			r.StartDate, r.EndDate = sp.start, sp.end
		}
		for _, m := range tr.PlayoffList {
			r.Matchups = append(r.Matchups, processPlayoffMatch(m))
		}
		b.Rounds = append(b.Rounds, r)
	}

	b.ChampionLabel = data.PlayoffTree.Champion
	if slot, ok := resolveChampion(data.PlayoffTree.Champion, data.FantasyTeamInfo); ok {
		b.Champion = &slot
	}
	return b, nil
}

// playoffChampionPlaceholder is what Fantrax reports before the final is
// decided. It is a label, not a team.
const playoffChampionPlaceholder = "Champion"

// resolveChampion maps the raw champion string to a team through the
// response's own team table. Anything that is empty, the placeholder, or a
// name no team carries is reported as undecided.
func resolveChampion(raw string, teams map[string]FantasyTeam) (PlayoffSlot, bool) {
	name := strings.TrimSpace(raw)
	if name == "" || name == playoffChampionPlaceholder {
		return PlayoffSlot{}, false
	}
	for id, t := range teams {
		if t.Name == name {
			return PlayoffSlot{Kind: PlayoffSlotTeam, TeamID: id, TeamName: t.Name}, true
		}
	}
	return PlayoffSlot{}, false
}

func processPlayoffMatch(m PlayoffTreeMatch) PlayoffMatchup {
	out := PlayoffMatchup{
		Home: playoffSlot(m.HomeID, m.HomeTeamName),
		Away: playoffSlot(m.AwayID, m.AwayTeamName),
	}
	home, hok := parsePlayoffScore(m.HomeScore)
	away, aok := parsePlayoffScore(m.AwayScore)
	if hok && aok {
		out.HomeScore, out.AwayScore, out.Scored = home, away, true
	}
	return out
}

// playoffSlot classifies one side of a pairing by Fantrax's id conventions.
func playoffSlot(id, name string) PlayoffSlot {
	switch {
	case id == "-1":
		return PlayoffSlot{Kind: PlayoffSlotBye}
	case playoffSeedRe.MatchString(id):
		n, _ := strconv.Atoi(playoffSeedRe.FindStringSubmatch(id)[1])
		return PlayoffSlot{Kind: PlayoffSlotSeed, Seed: n}
	default:
		return PlayoffSlot{Kind: PlayoffSlotTeam, TeamID: id, TeamName: name}
	}
}

// parsePlayoffScore reads a score cell; "" means no score has been reported.
func parsePlayoffScore(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// parsePlayoffDateRange parses "(Mon Sep 7, 2026 - Sun Sep 13, 2026)".
func parsePlayoffDateRange(sub string) (time.Time, time.Time, error) {
	s := strings.Trim(strings.TrimSpace(sub), "()")
	parts := strings.SplitN(s, " - ", 2)
	if len(parts) != 2 {
		return time.Time{}, time.Time{}, fmt.Errorf("playoff date range %q: want \"start - end\"", sub)
	}
	start, err := time.Parse(playoffDateLayout, strings.TrimSpace(parts[0]))
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("playoff date range %q: %w", sub, err)
	}
	end, err := time.Parse(playoffDateLayout, strings.TrimSpace(parts[1]))
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("playoff date range %q: %w", sub, err)
	}
	return start, end, nil
}

// GetPlayoffBracket fetches getStandings view=PLAYOFFS for the client's
// league and returns the processed bracket. Regular-season views never list
// playoff periods, so this is the only way to learn when the season really
// ends or who a team plays after the regular season.
func (c *Client) GetPlayoffBracket() (*PlayoffBracket, error) {
	resp, err := c.getStandingsView(StandingsViewPlayoffs)
	if err != nil {
		return nil, err
	}
	return ProcessPlayoffs(resp)
}

// getStandingsView posts one getStandings message for the given view and
// decodes the raw envelope.
func (c *Client) getStandingsView(view StandingsView) (*StandingsResponse, error) {
	fullRequest := BuildFullRequest(
		[]FantraxMessage{{
			Method: "getStandings",
			Data:   map[string]string{"leagueId": c.LeagueID, "view": string(view)},
		}},
		fmt.Sprintf("https://www.fantrax.com/fantasy/league/%s/standings", c.LeagueID),
	)
	jsonStr, err := json.Marshal(fullRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request payload: %w", err)
	}
	req, err := http.NewRequest("POST", "https://www.fantrax.com/fxpa/req?leagueId="+c.LeagueID, bytes.NewBuffer(jsonStr))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API returned non-200 status code: %d", resp.StatusCode)
	}
	body, err := ReadBody(resp)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	var out StandingsResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	return &out, nil
}
