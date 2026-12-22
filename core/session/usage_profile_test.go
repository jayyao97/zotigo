package session

import (
	"context"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/protocol"
)

func TestUsageProfilesSameModelMixedTurnAndLegacyRetry(t *testing.T) {
	store := newUsageStore(t)
	at := time.Date(2026, 12, 21, 16, 30, 0, 0, time.UTC)
	filter := usageFilter(mustLocation(t, "Asia/Shanghai"), "2026-12-22", "2026-12-22")
	get := func() UsageActivity {
		t.Helper()
		data, err := store.UsageActivity(context.Background(), filter)
		if err != nil {
			t.Fatal(err)
		}
		var sum UsageTotals
		for _, p := range data.ByProfile {
			wantInput := int64(0)
			if p.CacheRead > 0 {
				wantInput = p.Input + p.CacheRead + p.CacheWrite
			}
			if p.CacheInput != wantInput {
				t.Fatalf("profile denominator %+v", p)
			}
			sum.add(p.UsageTotals)
		}
		// CacheInput is derived per group, unlike metered token counts.
		want := data.Range
		sum.CacheInput, want.CacheInput = 0, 0
		if sum != want {
			t.Fatalf("lost or duplicated usage: %+v vs %+v", sum, data)
		}
		return data
	}
	first := TurnUsageRecord{SessionID: "s", TurnID: "one", Model: "same", CompletedAt: at, ProfileName: "one", Usage: protocol.Usage{InputTokens: 30, CacheReadInputTokens: 7, OutputTokens: 3}}
	recordUsage(t, store, first)
	var profile string
	if err := store.index.db.QueryRow("SELECT profile_name FROM turn_usage").Scan(&profile); err != nil || profile != "one" {
		t.Fatalf("stored %s %v", profile, err)
	}
	recordUsage(t, store, TurnUsageRecord{SessionID: "s", TurnID: "two", Model: "same", Channel: true, CompletedAt: at, ProfileName: "two", Usage: protocol.Usage{OutputTokens: 12}})
	mixed := TurnUsageRecord{SessionID: "s", TurnID: "mix", Model: "same", CompletedAt: at, Usage: protocol.Usage{InputTokens: 6, OutputTokens: 11, CacheCreationInputTokens: 3}, Parts: []ProfileUsage{
		{Runtime: "zotigo", ProfileName: "one", Usage: protocol.Usage{InputTokens: 6}},
		{Runtime: "zotigo", ProfileName: "two", Usage: protocol.Usage{OutputTokens: 11}},
		{Runtime: "zotigo", ProfileName: "one", Usage: protocol.Usage{CacheCreationInputTokens: 3}},
	}}
	recordUsage(t, store, mixed)
	recordUsage(t, store, mixed)
	recordUsage(t, store, TurnUsageRecord{SessionID: "s", TurnID: "old", Model: "same", CompletedAt: at, Usage: protocol.Usage{InputTokens: 4}})
	recordUsage(t, store, TurnUsageRecord{SessionID: "s", TurnID: "codex", Runtime: "codex", ProfileName: "ignored", Model: "same", CompletedAt: at, Usage: protocol.Usage{InputTokens: 5}})
	data := get()
	if data.Range.Total != 81 || data.Range.Turns != 5 || len(data.ByModel) != 2 || len(data.ByProfile) != 4 || data.ByProfile[0].ProfileName != "one" || data.ByProfile[0].Total != 49 || data.ByProfile[1].Total != 23 || data.ByProfile[2].Runtime != "codex" || data.ByProfile[3].Runtime != "unknown" {
		t.Fatalf("activity %+v", data)
	}
	filter.Channel = UsageChannelOnly
	if data = get(); len(data.ByProfile) != 1 || data.ByProfile[0].ProfileName != "two" || data.Range.Total != 12 {
		t.Fatalf("channel %+v", data)
	}
	filter.Channel = UsageChannelAll
	// Simulate an older binary replacing the same authoritative values. Its
	// model rollup is unchanged and it knows nothing about profile columns.
	if _, err := store.index.db.Exec(`INSERT INTO turn_usage(session_id,turn_id,runtime,model,status,is_channel,completed_at,input_tokens,cache_read_tokens,cache_write_tokens,output_tokens,total_tokens)
SELECT session_id,turn_id,runtime,model,status,is_channel,completed_at,input_tokens,cache_read_tokens,cache_write_tokens,output_tokens,total_tokens FROM turn_usage WHERE turn_id='one'
ON CONFLICT(session_id,turn_id) DO UPDATE SET total_tokens=excluded.total_tokens`); err != nil {
		t.Fatal(err)
	}
	if data = get(); data.ByProfile[0].Runtime != "unknown" || data.ByProfile[0].Total != 44 {
		t.Fatalf("legacy retry %+v", data)
	}
	first.ProfileName = "two"
	recordUsage(t, store, first)
	mixed.CompletedAt = at.Add(24 * time.Hour)
	recordUsage(t, store, mixed)
	if data = get(); len(data.ByProfile) != 3 || data.ByProfile[0].ProfileName != "two" || data.ByProfile[0].Total != 52 || data.Range.Total != 61 {
		t.Fatalf("retry %+v", data)
	}
	filter.Model = "missing"
	if data = get(); len(data.ByProfile) != 0 {
		t.Fatalf("model filter %+v", data)
	}
}

func TestUsageProfilesCrossRuntimeChild(t *testing.T) {
	store := newUsageStore(t)
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	recordUsage(t, store, TurnUsageRecord{SessionID: "s", TurnID: "a", Runtime: "codex", Model: "same", CompletedAt: at, Usage: protocol.Usage{OutputTokens: 15}, Parts: []ProfileUsage{
		{Runtime: "codex", Usage: protocol.Usage{OutputTokens: 10}},
		{Runtime: "zotigo", ProfileName: "child", Usage: protocol.Usage{OutputTokens: 5}},
	}})
	data, err := store.UsageActivity(context.Background(), usageFilter(time.UTC, "2026-12-22", "2026-12-22"))
	if err != nil || len(data.ByProfile) != 2 || data.ByProfile[0].Total != 10 || data.ByProfile[1].Total != 5 || data.ByModel[0].Total != 15 {
		t.Fatalf("activity %+v %v", data, err)
	}
}

func TestUsageProfilesPartialAndInvalidShares(t *testing.T) {
	store := newUsageStore(t)
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	r := TurnUsageRecord{SessionID: "s", TurnID: "turn", Model: "m", CompletedAt: at, Usage: protocol.Usage{OutputTokens: 10}, Parts: []ProfileUsage{
		{Runtime: "zotigo", ProfileName: "confirmed", Usage: protocol.Usage{OutputTokens: 6}},
	}}
	check := func(wantUnknown int64) {
		t.Helper()
		recordUsage(t, store, r)
		data, err := store.UsageActivity(context.Background(), usageFilter(time.UTC, "2026-12-22", "2026-12-22"))
		var unknown int64
		var totals UsageTotals
		for _, row := range data.ByProfile {
			if row.Runtime == "unknown" {
				unknown += row.Total
			}
			totals.add(row.UsageTotals)
		}
		if err != nil || totals != data.Range || totals.Total != 10 || unknown != wantUnknown {
			t.Fatalf("profiles %+v, err %v", data.ByProfile, err)
		}
	}
	check(4)
	r.Parts[0].Usage.OutputTokens = 11
	check(10)
	r.Runtime = "codex"
	r.Parts[0].Usage.OutputTokens = 6
	r.Parts[0].ProfileName = ""
	check(6)
}

func TestUsageProfilesCodexModels(t *testing.T) {
	store := newUsageStore(t)
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	for id, model := range map[string]string{"a": "alpha", "b": "beta", "c": "alpha", "d": ""} {
		recordUsage(t, store, TurnUsageRecord{SessionID: "s", TurnID: id, Runtime: "codex", Model: model, CompletedAt: at, Usage: protocol.Usage{OutputTokens: 10}})
	}
	data, err := store.UsageActivity(context.Background(), usageFilter(time.UTC, "2026-12-22", "2026-12-22"))
	if err != nil || len(data.ByProfile) != 3 || data.ByProfile[0].Total != 20 || data.ByProfile[0].Model != "alpha" || data.ByProfile[1].Model != "" || data.ByProfile[2].Model != "beta" || data.Range.Total != 40 {
		t.Fatalf("Codex models merged: %+v %v", data.ByProfile, err)
	}
}

func TestUsageProfilesCodexChildModelIsIndependent(t *testing.T) {
	store := newUsageStore(t)
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	parts := []ProfileUsage{
		{Runtime: "codex", Model: "parent", Usage: protocol.Usage{OutputTokens: 8}},
		{Runtime: "codex", Model: "child", Usage: protocol.Usage{OutputTokens: 5}},
		{Runtime: "codex", Usage: protocol.Usage{OutputTokens: 3}},
	}
	r := TurnUsageRecord{SessionID: "s", TurnID: "a", Runtime: "codex", Model: "parent", CompletedAt: at, Usage: protocol.Usage{OutputTokens: 16}, Parts: parts}
	recordUsage(t, store, r)
	recordUsage(t, store, r)
	recordUsage(t, store, TurnUsageRecord{SessionID: "s", TurnID: "b", Runtime: "codex", Model: "child", CompletedAt: at, Usage: protocol.Usage{OutputTokens: 1}})
	data, err := store.UsageActivity(context.Background(), usageFilter(time.UTC, "2026-12-22", "2026-12-22"))
	if err != nil || len(data.ByProfile) != 3 || data.ByProfile[0].Model != "parent" || data.ByProfile[0].Total != 8 || data.ByProfile[1].Model != "child" || data.ByProfile[1].Total != 6 || data.ByProfile[2].Model != "" || data.ByProfile[2].Total != 3 || data.Range.Total != 17 || data.Range.Turns != 2 {
		t.Fatalf("Codex attribution: %+v %v", data, err)
	}
}

func TestUsageProfileCacheIsIndependentOfSiblingProfiles(t *testing.T) {
	store := newUsageStore(t)
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	filter := usageFilter(time.UTC, "2026-12-22", "2026-12-22")
	add := func(turn, profile string, input, read, write int) {
		t.Helper()
		recordUsage(t, store, TurnUsageRecord{SessionID: "s", TurnID: turn, Runtime: "zotigo", Model: "flash", CompletedAt: at, ProfileName: profile, Usage: protocol.Usage{InputTokens: input, CacheReadInputTokens: read, CacheCreationInputTokens: write}})
	}
	add("a", "direct", 10, 80, 10)
	add("b", "relay", 50, 0, 0)
	check := func(relayRead, relayInput, modelInput int64) {
		t.Helper()
		data, err := store.UsageActivity(context.Background(), filter)
		if err != nil || len(data.ByModel) != 1 || data.ByModel[0].CacheInput != modelInput || data.Range.Total != modelInput || data.Range.CacheInput != modelInput {
			t.Fatalf("model totals changed: %+v %v", data, err)
		}
		rows := map[string]UsageProfile{}
		for _, row := range data.ByProfile {
			rows[row.ProfileName] = row
		}
		if len(rows) != 2 || rows["direct"].CacheRead != 80 || rows["direct"].CacheInput != 100 || rows["relay"].CacheRead != relayRead || rows["relay"].CacheInput != relayInput || rows["relay"].Total != modelInput-100 {
			t.Fatalf("unexpected profile rates: %+v", rows)
		}
	}
	check(0, 0, 150)
	add("c", "relay", 30, 20, 0)
	check(20, 100, 200)
	add("c", "relay", 50, 0, 0)
	check(0, 0, 200)
}
