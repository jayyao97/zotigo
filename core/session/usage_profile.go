package session

import (
	"context"
	"database/sql"
	"sort"

	"github.com/jayyao97/zotigo/core/protocol"
)

// ProfileUsage is a share of an already counted turn, never an extra charge.
type ProfileUsage struct {
	Model       string // Codex has no Zotigo profile.
	Runtime     string
	ProfileName string
	Usage       protocol.Usage
}

type profileKey struct{ runtime, name string }

type UsageProfile struct {
	Model       string `json:"model,omitempty"`
	Runtime     string `json:"runtime"`
	ProfileName string `json:"profile_name"`
	UsageTotals
}

func (t *UsageTotals) subtract(other UsageTotals) {
	t.Total -= other.Total
	t.Input -= other.Input
	t.CacheRead -= other.CacheRead
	t.CacheWrite -= other.CacheWrite
	t.Output -= other.Output
	t.Turns -= other.Turns
}

func recordProfiles(ctx context.Context, tx *sql.Tx, r TurnUsageRecord, total protocol.Usage) error {
	parts := r.Parts
	if len(parts) == 0 && r.ProfileName != "" && r.Runtime == "zotigo" {
		parts = []ProfileUsage{{Runtime: r.Runtime, ProfileName: r.ProfileName, Usage: total}}
	}
	if len(parts) == 0 {
		return nil
	}
	shares := map[profileKey]protocol.Usage{}
	var first profileKey
	var sum protocol.Usage
	for _, part := range parts {
		usage := part.Usage.Normalized()
		usage.ReasoningTokens = nil
		if usage == (protocol.Usage{}) {
			continue
		}
		key := profileKey{part.Runtime, part.ProfileName}
		if key.runtime == "codex" {
			key.name = part.Model
		} else if key.runtime != "zotigo" || key.name == "" {
			// An unidentified child must not inherit a Codex parent's runtime.
			if r.Runtime != "codex" {
				continue
			}
			key = profileKey{runtime: "unknown"}
		}
		if len(shares) == 0 {
			first = key
		}
		shares[key] = shares[key].Add(usage)
		sum = sum.Add(usage)
	}
	// Never let inconsistent optional attribution inflate the authoritative totals.
	if sum.TotalTokens > total.TotalTokens || sum.InputTokens > total.InputTokens || sum.OutputTokens > total.OutputTokens ||
		sum.CacheCreationInputTokens > total.CacheCreationInputTokens || sum.CacheReadInputTokens > total.CacheReadInputTokens {
		return nil
	}
	total.ReasoningTokens = nil
	if len(shares) == 1 && first.runtime == "zotigo" && first.name != "" && sum == total {
		if _, err := tx.ExecContext(ctx, `UPDATE turn_usage SET profile_name=? WHERE session_id=? AND turn_id=?`, first.name, r.SessionID, r.TurnID); err != nil {
			return err
		}
	}
	for key, u := range shares {
		// A shared turn contributes one turn count, to its first metered profile.
		_, err := tx.ExecContext(ctx, `INSERT INTO turn_usage_profiles(session_id,turn_id,runtime,source_key,turns,
  input_tokens,cache_read_tokens,cache_write_tokens,output_tokens,total_tokens) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			r.SessionID, r.TurnID, key.runtime, key.name, key == first, u.InputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens, u.OutputTokens, u.TotalTokens)
		if err != nil {
			return err
		}
	}
	return nil
}

func profileRows(profiles map[profileKey]UsageTotals) []UsageProfile {
	rows := make([]UsageProfile, 0, len(profiles))
	for key, totals := range profiles {
		// Evaluate the entire filtered profile, including calls with zero reads.
		// Another profile on the same model cannot establish cache reporting.
		if totals.CacheRead > 0 {
			totals.CacheInput = totals.Input + totals.CacheRead + totals.CacheWrite
		}
		row := UsageProfile{Runtime: key.runtime, UsageTotals: totals}
		if key.runtime == "codex" {
			row.Model = key.name
		} else {
			row.ProfileName = key.name
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Total != b.Total {
			return a.Total > b.Total
		}
		if a.Runtime != b.Runtime {
			return a.Runtime < b.Runtime
		}
		if a.ProfileName != b.ProfileName {
			return a.ProfileName < b.ProfileName
		}
		return a.Model < b.Model
	})
	return rows
}
