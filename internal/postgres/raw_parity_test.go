package postgres

import (
	"encoding/json/jsontext"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawsync"
)

func sampleRawParitySnapshot() rawParitySnapshot {
	occurred := time.Date(2026, 6, 1, 12, 0, 0, 123456000, time.UTC)
	return rawParitySnapshot{
		Session: db.Session{
			ID:                          "claude:sess-1",
			Project:                     "sample-project",
			ProjectAssigned:             true,
			Machine:                     "laptop-a",
			Agent:                       "claude",
			AgentLabel:                  "Claude Code",
			Entrypoint:                  "cli",
			SessionKind:                 "interactive",
			FirstMessage:                new("hello world"),
			DisplayName:                 new("My Session"),
			StartedAt:                   new("2026-06-01T12:00:00.123456Z"),
			EndedAt:                     new("2026-06-01T12:05:00.654321Z"),
			MessageCount:                2,
			UserMessageCount:            1,
			ParentSessionID:             new("claude:parent-1"),
			RelationshipType:            "subagent",
			TotalOutputTokens:           500,
			PeakContextTokens:           12000,
			HasTotalOutputTokens:        true,
			HasPeakContextTokens:        true,
			IsAutomated:                 false,
			ToolFailureSignalCount:      1,
			ToolRetryCount:              2,
			EditChurnCount:              3,
			ConsecutiveFailureMax:       1,
			Outcome:                     "completed",
			OutcomeConfidence:           "high",
			EndedWithRole:               "assistant",
			FinalFailureStreak:          0,
			CompactionCount:             1,
			MidTaskCompactionCount:      0,
			ContextPressureMax:          new(0.65),
			HealthScore:                 new(92),
			HealthGrade:                 new("A"),
			HasToolCalls:                true,
			HasContextData:              true,
			SecretLeakCount:             1,
			SecretsRulesVersion:         "v1",
			FrictionCount:               1,
			FrictionRulesVersion:        "f1",
			FrictionHash:                "hash-1",
			QualitySignalVersion:        3,
			ShortPromptCount:            1,
			UnstructuredStart:           false,
			MissingSuccessCriteriaCount: 0,
			MissingVerificationCount:    1,
			DuplicatePromptCount:        0,
			NoCodeContextCount:          0,
			RunawayToolLoopCount:        0,
			DataVersion:                 200,
			Cwd:                         "/work/sample",
			GitBranch:                   "main",
			PRLinks: []db.PRLink{
				{URL: "https://github.com/org/repo/pull/42", Repository: "org/repo", Number: 42, Host: "github.com"},
			},
			Labels:               []string{"local-label"},
			SourceSessionID:      "sess-1",
			SourceVersion:        "2.1.0",
			GroupKey:             "grp-1",
			TranscriptFidelity:   "full",
			ParserMalformedLines: 0,
			IsTruncated:          false,
			TerminationStatus:    new("completed"),
		},
		Messages: []db.Message{
			{
				ID:                10,
				SessionID:         "claude:sess-1",
				Ordinal:           0,
				Role:              "user",
				Content:           "run tests",
				ThinkingText:      "",
				Timestamp:         "2026-06-01T12:00:00.123456Z",
				HasThinking:       false,
				HasToolUse:        false,
				ContentLength:     9,
				Model:             "claude-opus",
				ReasoningEffort:   "high",
				ProviderID:        "anthropic",
				TokenUsage:        jsontext.Value(`{"b":2,"a":9007199254740993}`),
				ContextTokens:     1000,
				OutputTokens:      250,
				HasContextTokens:  true,
				HasOutputTokens:   true,
				ClaudeMessageID:   "msg-1",
				ClaudeRequestID:   "req-1",
				IsSystem:          false,
				SourceType:        "user",
				SourceSubtype:     "prompt",
				PromptSource:      "interactive",
				SourceUUID:        "uuid-1",
				SourceParentUUID:  "uuid-0",
				IsSidechain:       false,
				IsCompactBoundary: false,
				ToolCalls: []db.ToolCall{
					{
						MessageID:           10,
						SessionID:           "claude:sess-1",
						CallIndex:           0,
						ToolName:            "Bash",
						Category:            "shell",
						ToolUseID:           "tu-1",
						InputJSON:           `{"cmd":"go test","n":1e2}`,
						FilePath:            "/work/sample/foo.go",
						SkillName:           "go",
						ResultContentLength: 2,
						ResultContent:       "ok",
						SubagentSessionID:   "claude:sub-1",
						ObservedOutcome:     new("success"),
						ObservedRepeat:      new("none"),
						SequenceEnding:      new("done"),
						ResultEvents: []db.ToolResultEvent{
							{
								EventIndex:        0,
								ToolUseID:         "tu-1",
								AgentID:           "agent-1",
								SubagentSessionID: "claude:sub-evt-1",
								Source:            "tool_result",
								Status:            "ok",
								Content:           "ok",
								ContentLength:     2,
								Timestamp:         "2026-06-01T12:00:01.000000Z",
							},
						},
					},
				},
			},
		},
		UsageEvents: []db.UsageEvent{
			{
				ID:                       1,
				SessionID:                "claude:sess-1",
				MessageOrdinal:           new(0),
				Source:                   "assistant",
				Model:                    "claude-opus",
				ProviderID:               "anthropic",
				InputTokens:              100,
				OutputTokens:             250,
				CacheCreationInputTokens: 50,
				CacheReadInputTokens:     25,
				ReasoningTokens:          10,
				Cost:                     &money.Money{Microdollars: 1500},
				CostStatus:               "calculated",
				CostSource:               "catalog",
				OccurredAt:               "2026-06-01T12:00:01.000000Z",
				DedupKey:                 "dk-1",
			},
		},
		PlanUsage: &db.SessionPlanUsage{
			HasPlanUsage:    true,
			DataAsOf:        "2026-06-01T12:05:00Z",
			DataStatus:      "complete",
			UsageSource:     "codex-cloud",
			WeeklyPercent:   new(12.5),
			FiveHourPercent: new(3.25),
			Credits:         new("4.50"),
			Groups: []db.SessionPlanUsageGroup{
				{
					Model:             "gpt-5",
					ReasoningEffort:   "high",
					Speed:             "standard",
					ProductExperience: "cloud",
					WeeklyPercent:     new(12.5),
					FiveHourPercent:   new(3.25),
					Credits:           new("4.50"),
				},
			},
			Final:           true,
			OutcomeKind:     "counted_under",
			OutcomeAt:       "2026-06-01T12:05:00Z",
			CountedUnder:    "claude:root-1",
			HasCoverage:     true,
			LastCaptureAt:   "2026-06-01T12:05:00Z",
			UncapturedTurns: 0,
		},
		SessionTotal: &db.SessionUsageTotal{
			Source:        "claude-cost-state",
			SubagentScope: "included",
			Cost:          &money.Money{Microdollars: 4200},
			Incomplete:    false,
			Models: []db.SessionUsageTotalModel{
				{
					Model:                    "claude-opus",
					InputTokens:              100,
					OutputTokens:             250,
					ReasoningTokens:          10,
					CacheCreationInputTokens: 50,
					CacheReadInputTokens:     25,
					WebSearchRequests:        1,
					Cost:                     &money.Money{Microdollars: 4200},
				},
			},
		},
		Secrets: []db.SecretFinding{
			{
				SessionID:      "claude:sess-1",
				RuleName:       "generic-token",
				Confidence:     "high",
				LocationKind:   "message",
				MessageOrdinal: 0,
				CallIndex:      new(0),
				EventIndex:     new(0),
				MatchStart:     1,
				MatchEnd:       5,
				MatchIndex:     0,
				RedactedMatch:  "tok_***",
				RulesVersion:   "v1",
			},
		},
		Friction: []db.FrictionFinding{
			{
				SessionID:      "claude:sess-1",
				Kind:           string(friction.KindCorrection),
				Detector:       "correction.coding",
				MessageOrdinal: new(0),
				CallIndex:      new(0),
				ToolName:       "Bash",
				Label:          "repeated failure",
				Text:           "retried twice",
				Evidence:       "exit 1",
				Title:          "[friction/correction] claude:sess-1: retried twice",
				Fingerprint:    friction.FingerprintTitle("[friction/correction] claude:sess-1: retried twice"),
				OccurredAt:     &occurred,
				Seq:            1,
				RulesVersion:   "f1",
			},
		},
		RawLinks: []rawParityLink{
			{Kind: "parent", Ordinal: -1, CallIndex: -1, EventIndex: -1, TargetAlias: "claude:parent-1", Targets: []string{"raw-parent-1"}},
			{Kind: "usage_root", Ordinal: -1, CallIndex: -1, EventIndex: -1, TargetAlias: "claude:root-1", Targets: []string{"raw-root-1"}},
			{Kind: "call", Ordinal: 0, CallIndex: 0, EventIndex: -1, TargetAlias: "claude:sub-1", Targets: []string{"raw-sub-1"}},
			{Kind: "event", Ordinal: 0, CallIndex: 0, EventIndex: 0, TargetAlias: "claude:sub-evt-1", Targets: []string{"raw-sub-evt-1"}},
		},
		MessageCounters: map[int]rawParityMessageCounters{
			0: {UsageOutputTokens: new(int64(250)), UsageWebSearchRequests: new(int64(1))},
		},
	}
}

func sampleRawToLegacyMap() map[string]string {
	return map[string]string{
		"raw-parent-1":  "claude:parent-1",
		"raw-root-1":    "claude:root-1",
		"raw-sub-1":     "claude:sub-1",
		"raw-sub-evt-1": "claude:sub-evt-1",
	}
}

func TestCompareRawParitySnapshotsEqualAndNormalization(t *testing.T) {
	legacy := sampleRawParitySnapshot()
	hosted := sampleRawParitySnapshot()

	// Vary transport/masked fields and equivalent encodings on hosted.
	hosted.Session.ID = "raw-row-abc"
	hosted.Session.Machine = "hosted"
	hosted.Session.DisplayName = new("Renamed on hosted")
	hosted.Session.Labels = nil
	hosted.Session.CreatedAt = "2026-07-01T00:00:00Z"
	hosted.Session.StartedAt = new("2026-06-01T14:00:00.123456999+02:00")
	hosted.Session.FilePath = new("/different/path")
	hosted.Messages[0].ID = 999
	hosted.Messages[0].SessionID = "raw-row-abc"
	hosted.Messages[0].DialogueText = new("derived dialogue")
	hosted.Messages[0].TokenUsage = jsontext.Value(`{ "a": 9007199254740993 , "b": 2 }`)
	hosted.Messages[0].ToolCalls[0].MessageID = 999
	hosted.Messages[0].ToolCalls[0].SessionID = "raw-row-abc"
	hosted.Messages[0].ToolCalls[0].InputJSON = `{ "n": 1e2, "cmd": "go test" }`
	hosted.Friction[0].Title = "[friction/correction] raw-row-abc: retried twice"
	hosted.Friction[0].Fingerprint = friction.FingerprintTitle(hosted.Friction[0].Title)

	diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
	require.NoError(t, err)
	assert.Empty(t, diff.Differing)
	assert.Empty(t, diff.Notes)
}

func TestCompareRawParityFullStructCoverage(t *testing.T) {
	// Every exported field of db.Session that is NOT explicitly masked must
	// trigger a diff when mutated (guarding against the #2573 allowlist bug).
	sessionType := reflect.TypeFor[db.Session]()
	for f := range sessionType.Fields() {
		if !f.IsExported() || rawParityMaskedSessionFields[f.Name] {
			continue
		}
		t.Run("Session."+f.Name, func(t *testing.T) {
			legacy := sampleRawParitySnapshot()
			hosted := sampleRawParitySnapshot()
			mutateExportedField(&hosted.Session, f.Name)
			diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
			require.NoError(t, err)
			assert.Contains(t, diff.Differing, "sessions."+parityFieldName(f.Name))
		})
	}

	// Verify quality signal, recency signal, and tool observation fields
	// independently of production comparison lists so dropping any field from
	// rawParitySignalFields/rawParityRecencySignalFields/rawParityToolObservationFields
	// fails the test immediately.
	requiredSessionSignals := []struct {
		field    string
		wantDiff string
	}{
		{"ToolFailureSignalCount", "sessions.tool_failure_signal_count"},
		{"ToolRetryCount", "sessions.tool_retry_count"},
		{"EditChurnCount", "sessions.edit_churn_count"},
		{"ConsecutiveFailureMax", "sessions.consecutive_failure_max"},
		{"EndedWithRole", "sessions.ended_with_role"},
		{"FinalFailureStreak", "sessions.final_failure_streak"},
		{"CompactionCount", "sessions.compaction_count"},
		{"MidTaskCompactionCount", "sessions.mid_task_compaction_count"},
		{"ContextPressureMax", "sessions.context_pressure_max"},
		{"HasToolCalls", "sessions.has_tool_calls"},
		{"HasContextData", "sessions.has_context_data"},
		{"ShortPromptCount", "sessions.short_prompt_count"},
		{"UnstructuredStart", "sessions.unstructured_start"},
		{"MissingSuccessCriteriaCount", "sessions.missing_success_criteria_count"},
		{"MissingVerificationCount", "sessions.missing_verification_count"},
		{"DuplicatePromptCount", "sessions.duplicate_prompt_count"},
		{"NoCodeContextCount", "sessions.no_code_context_count"},
		{"RunawayToolLoopCount", "sessions.runaway_tool_loop_count"},
		{"Outcome", "sessions.outcome"},
		{"OutcomeConfidence", "sessions.outcome_confidence"},
		{"HealthScore", "sessions.health_score"},
		{"HealthGrade", "sessions.health_grade"},
	}
	for _, tc := range requiredSessionSignals {
		t.Run("SessionSignal."+tc.field, func(t *testing.T) {
			legacy := sampleRawParitySnapshot()
			hosted := sampleRawParitySnapshot()
			mutateExportedField(&hosted.Session, tc.field)
			diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
			require.NoError(t, err)
			assert.Contains(t, diff.Differing, tc.wantDiff)
		})
	}

	requiredToolObservations := []struct {
		field    string
		wantDiff string
	}{
		{"ObservedOutcome", "tool_calls.observed_outcome"},
		{"ObservedRepeat", "tool_calls.observed_repeat"},
		{"SequenceEnding", "tool_calls.sequence_ending"},
	}
	for _, tc := range requiredToolObservations {
		t.Run("ToolObservation."+tc.field, func(t *testing.T) {
			legacy := sampleRawParitySnapshot()
			hosted := sampleRawParitySnapshot()
			mutateExportedField(&hosted.Messages[0].ToolCalls[0], tc.field)
			diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
			require.NoError(t, err)
			assert.Contains(t, diff.Differing, tc.wantDiff)
		})
	}

	// Every exported unmasked field of Message, ToolCall, ToolResultEvent,
	// UsageEvent, SessionPlanUsage, SessionUsageTotal, SecretFinding, FrictionFinding.
	checkStruct := func(t *testing.T, table string, typ reflect.Type, masked map[string]bool, mutate func(*rawParitySnapshot, string)) {
		t.Helper()
		for f := range typ.Fields() {
			if !f.IsExported() || masked[f.Name] {
				continue
			}
			t.Run(table+"."+f.Name, func(t *testing.T) {
				legacy := sampleRawParitySnapshot()
				hosted := sampleRawParitySnapshot()
				mutate(&hosted, f.Name)
				diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
				require.NoError(t, err)
				assert.Contains(t, diff.Differing, table+"."+parityFieldName(f.Name))
			})
		}
	}

	checkStruct(t, "messages", reflect.TypeFor[db.Message](), rawParityMaskedMessageFields, func(s *rawParitySnapshot, name string) {
		if name == "Ordinal" {
			s.Messages[0].Ordinal = 99
			s.RawLinks[2].Ordinal = 99
			s.RawLinks[3].Ordinal = 99
			return
		}
		mutateExportedField(&s.Messages[0], name)
	})
	checkStruct(t, "tool_calls", reflect.TypeFor[db.ToolCall](), rawParityMaskedToolCallFields, func(s *rawParitySnapshot, name string) {
		if name == "CallIndex" {
			s.Messages[0].ToolCalls[0].CallIndex = 99
			s.RawLinks[2].CallIndex = 99
			s.RawLinks[3].CallIndex = 99
			return
		}
		mutateExportedField(&s.Messages[0].ToolCalls[0], name)
	})
	checkStruct(t, "tool_result_events", reflect.TypeFor[db.ToolResultEvent](), rawParityMaskedToolResultEventFields, func(s *rawParitySnapshot, name string) {
		if name == "EventIndex" {
			s.Messages[0].ToolCalls[0].ResultEvents[0].EventIndex = 99
			s.RawLinks[3].EventIndex = 99
			return
		}
		mutateExportedField(&s.Messages[0].ToolCalls[0].ResultEvents[0], name)
	})
	checkStruct(t, "usage_events", reflect.TypeFor[db.UsageEvent](), rawParityMaskedUsageEventFields, func(s *rawParitySnapshot, name string) {
		mutateExportedField(&s.UsageEvents[0], name)
	})
	checkStruct(t, "session_plan_usage", reflect.TypeFor[db.SessionPlanUsage](), rawParityMaskedPlanUsageFields, func(s *rawParitySnapshot, name string) {
		mutateExportedField(s.PlanUsage, name)
	})
	checkStruct(t, "session_usage_totals", reflect.TypeFor[db.SessionUsageTotal](), rawParityMaskedSessionTotalFields, func(s *rawParitySnapshot, name string) {
		mutateExportedField(s.SessionTotal, name)
	})
	checkStruct(t, "secret_findings", reflect.TypeFor[db.SecretFinding](), rawParityMaskedSecretFindingFields, func(s *rawParitySnapshot, name string) {
		mutateExportedField(&s.Secrets[0], name)
	})
	checkStruct(t, "friction_findings", reflect.TypeFor[db.FrictionFinding](), rawParityMaskedFrictionFindingFields, func(s *rawParitySnapshot, name string) {
		mutateExportedField(&s.Friction[0], name)
	})
}

func mutateExportedField(ptr any, name string) {
	v := reflect.ValueOf(ptr).Elem().FieldByName(name)
	switch v.Kind() {
	case reflect.String:
		v.SetString(v.String() + "-changed")
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Int, reflect.Int64:
		v.SetInt(v.Int() + 1)
	case reflect.Float64:
		v.SetFloat(v.Float() + 0.5)
	case reflect.Pointer:
		switch v.Type().Elem().Kind() {
		case reflect.String:
			v.Set(reflect.ValueOf(new("mutated-str")))
		case reflect.Int:
			v.Set(reflect.ValueOf(new(777)))
		case reflect.Float64:
			v.Set(reflect.ValueOf(new(99.5)))
		default:
			switch v.Type().Elem() {
			case reflect.TypeFor[money.Money]():
				v.Set(reflect.ValueOf(&money.Money{Microdollars: 999999}))
			case reflect.TypeFor[time.Time]():
				t := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
				v.Set(reflect.ValueOf(&t))
			default:
				panic("unhandled pointer field: " + name + " " + v.Type().String())
			}
		}
	case reflect.Slice:
		switch v.Type() {
		case reflect.TypeFor[jsontext.Value]():
			v.Set(reflect.ValueOf(jsontext.Value(`{"changed":1}`)))
		case reflect.TypeFor[db.SkillInvocations]():
			v.Set(reflect.ValueOf(db.SkillInvocations{{SkillName: "review"}}))
		case reflect.TypeFor[[]db.PRLink]():
			v.Set(reflect.ValueOf([]db.PRLink{{URL: "https://github.com/org/repo/pull/999", Number: 999}}))
		case reflect.TypeFor[[]db.SessionPlanUsageGroup]():
			v.Set(reflect.ValueOf([]db.SessionPlanUsageGroup{{Model: "other-model"}}))
		case reflect.TypeFor[[]db.SessionUsageTotalModel]():
			v.Set(reflect.ValueOf([]db.SessionUsageTotalModel{{Model: "other-model", InputTokens: 9}}))
		default:
			panic("unhandled slice field: " + name + " " + v.Type().String())
		}
	default:
		panic("unhandled field kind: " + name + " " + v.Kind().String())
	}
}

func TestCompareRawParityInvalidUTF8NaNAndVerbatimJSONNumbers(t *testing.T) {
	t.Run("invalid UTF-8 bytes compare safely without collapsing distinct sequences", func(t *testing.T) {
		a := sampleRawParitySnapshot()
		b := sampleRawParitySnapshot()
		a.Messages[0].Content = "bad:\xff\xfe"
		b.Messages[0].Content = "bad:\xff\xfe"
		a.Messages[0].TokenUsage = jsontext.Value("{\"x\":\"\xff\"}")
		b.Messages[0].TokenUsage = jsontext.Value("{\"x\":\"\xff\"}")

		diff, err := compareRawParitySnapshots(a, b, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Empty(t, diff.Differing)

		// Distinct invalid byte sequences must NOT collapse to the same replacement char.
		b.Messages[0].TokenUsage = jsontext.Value("{\"x\":\"\xfe\"}")
		diff, err = compareRawParitySnapshots(a, b, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"messages.token_usage"}, diff.Differing)
	})

	t.Run("NaN equals NaN and +Inf differs from -Inf", func(t *testing.T) {
		a := sampleRawParitySnapshot()
		b := sampleRawParitySnapshot()
		a.Session.ContextPressureMax = new(math.NaN())
		b.Session.ContextPressureMax = new(math.NaN())
		a.PlanUsage.WeeklyPercent = new(math.Inf(1))
		b.PlanUsage.WeeklyPercent = new(math.Inf(1))

		diff, err := compareRawParitySnapshots(a, b, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Empty(t, diff.Differing)

		b.PlanUsage.WeeklyPercent = new(math.Inf(-1))
		diff, err = compareRawParitySnapshots(a, b, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"session_plan_usage.weekly_percent"}, diff.Differing)
	})

	t.Run("JSON large integers and numeric spellings stay exact", func(t *testing.T) {
		a := sampleRawParitySnapshot()
		b := sampleRawParitySnapshot()
		a.Messages[0].TokenUsage = jsontext.Value(`{"id":9007199254740993}`)
		b.Messages[0].TokenUsage = jsontext.Value(`{"id":9007199254740992}`)
		diff, err := compareRawParitySnapshots(a, b, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"messages.token_usage"}, diff.Differing)

		a.Messages[0].ToolCalls[0].InputJSON = `{"n":1e2}`
		b.Messages[0].ToolCalls[0].InputJSON = `{"n":100}`
		diff, err = compareRawParitySnapshots(a, b, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Contains(t, diff.Differing, "tool_calls.input_json")
	})

	t.Run("missing session_usage_totals row is detected", func(t *testing.T) {
		a := sampleRawParitySnapshot()
		b := sampleRawParitySnapshot()
		b.SessionTotal = nil
		diff, err := compareRawParitySnapshots(a, b, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"session_usage_totals.present"}, diff.Differing)
	})

	t.Run("malformed pr_links does not compare equal to empty", func(t *testing.T) {
		a := sampleRawParitySnapshot()
		b := sampleRawParitySnapshot()
		a.Session.PRLinks = nil
		b.Session.PRLinks = nil
		a.RawPRLinks = ""
		b.RawPRLinks = "broken"
		diff, err := compareRawParitySnapshots(a, b, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"sessions.pr_links"}, diff.Differing)
	})

	t.Run("message usage counters and orphan rows are detected without aborting", func(t *testing.T) {
		a := sampleRawParitySnapshot()
		b := sampleRawParitySnapshot()
		b.MessageCounters[0] = rawParityMessageCounters{
			UsageOutputTokens:      new(int64(250)),
			UsageWebSearchRequests: new(int64(9)),
		}
		b.OrphanToolCalls = 1
		diff, err := compareRawParitySnapshots(a, b, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"messages.usage_web_search_requests", "tool_calls.orphan"}, diff.Differing)
	})
}

func TestCompareRawParityVersionSkewAndRecencyGating(t *testing.T) {
	t.Run("legacy disabled friction and pending recency emit notes", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()

		legacy.Session.FrictionRulesVersion = ""
		legacy.Friction = nil
		hosted.Session.SignalsPendingSince = new("2026-06-01T12:05:00Z")
		hosted.Session.Outcome = "unknown"
		hosted.Session.HealthScore = nil

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Empty(t, diff.Differing)
		assert.Contains(t, diff.Notes, "friction_rules_version_skew")
		assert.Contains(t, diff.Notes, "signals_pending_recency")
	})

	t.Run("hosted lag on friction or quality signals fails instead of hiding skew", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		hosted.Session.QualitySignalVersion = 0
		hosted.Session.FrictionRulesVersion = ""
		hosted.Friction = nil

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Contains(t, diff.Differing, "sessions.quality_signal_version")
		assert.Contains(t, diff.Differing, "sessions.friction_rules_version")
	})

	t.Run("skipped friction versions across different rules versions note skew without failing", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		legacy.Session.FrictionRulesVersion = "friction-v1:skipped"
		legacy.Session.FrictionCount = 0
		legacy.Friction = nil
		hosted.Session.FrictionRulesVersion = "friction-v2:skipped"
		hosted.Session.FrictionCount = 0
		hosted.Friction = nil

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Empty(t, diff.Differing)
		assert.Contains(t, diff.Notes, "friction_rules_version_skew")

		// Completed legacy friction against skipped hosted friction must still fail.
		legacy.Session.FrictionRulesVersion = "friction-v1"
		legacy.Session.FrictionCount = 1
		legacy.Friction = sampleRawParitySnapshot().Friction
		diff, err = compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Contains(t, diff.Differing, "sessions.friction_rules_version")
	})

	t.Run("local project_assigned override passes with note when project matches and fails when project differs", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		legacy.Session.ProjectAssigned = true
		hosted.Session.ProjectAssigned = false

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Empty(t, diff.Differing)
		assert.Contains(t, diff.Notes, "local_project_override")

		hosted.Session.Project = "different-project"
		diff, err = compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"sessions.project"}, diff.Differing)
		assert.Contains(t, diff.Notes, "local_project_override")
	})
}

func TestCompareRawParityRelationships(t *testing.T) {
	t.Run("missing raw link cannot pass even if literal parent string matches", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		hosted.RawLinks[0].Targets = nil
		hosted.RawLinks[0].Missing = true

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"relationships.parent"}, diff.Differing)
	})

	t.Run("cleared materialized parent fails even when raw_session_links remains", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		hosted.Session.ParentSessionID = nil

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"relationships.parent"}, diff.Differing)
	})

	t.Run("orphan call link records discrepancy instead of returning error", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		hosted.Messages[0].ToolCalls = nil

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Contains(t, diff.Differing, "tool_calls.count")
		assert.Contains(t, diff.Differing, "relationships.call_subagent")
	})

	t.Run("fork source without its link fails", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		legacy.Session.ForkedFromSessionID = "claude:fork-src"
		hosted.Session.ForkedFromSessionID = "claude:fork-src"
		rawToLegacy := sampleRawToLegacyMap()
		rawToLegacy["raw-fork-src"] = "claude:fork-src"

		diff, err := compareRawParitySnapshots(legacy, hosted, rawToLegacy, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"relationships.forked_from"}, diff.Differing)
	})

	t.Run("plural usage_root targets fail parity", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		hosted.RawLinks[1].Targets = []string{"raw-root-1", "raw-root-2"}

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"relationships.usage_root"}, diff.Differing)
	})

	t.Run("stale usage_root link from shorter folded capture is ignored when materialized counted_under is empty", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		legacy.PlanUsage.CountedUnder = ""
		hosted.PlanUsage.CountedUnder = ""
		// hosted.RawLinks[1] still carries a stale usage_root link from a shorter branch.

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Empty(t, diff.Differing)
	})

	t.Run("distinct usage_root aliases on folded branches resolve the materialized alias only", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		hosted.RawLinks = append(hosted.RawLinks, rawParityLink{
			Kind:        "usage_root",
			Ordinal:     -1,
			CallIndex:   -1,
			EventIndex:  -1,
			TargetAlias: "claude:stale-root",
			Targets:     []string{"raw-stale-root"},
		})

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Empty(t, diff.Differing)
	})
}

func TestResolveRawParityProviderAgents(t *testing.T) {
	agents, err := resolveRawParityProviderAgents("codebuff")
	require.NoError(t, err)
	assert.Contains(t, agents, "codebuff")
	assert.Contains(t, agents, "freebuff")

	_, err = resolveRawParityProviderAgents("not-a-real-provider")
	require.ErrorContains(t, err, "unknown raw parity provider")
}

func TestRawSessionIdentityIsSourceLocal(t *testing.T) {
	assert.True(t, rawSessionIdentityIsSourceLocal(string(parser.AgentPiebald)))
	assert.True(t, rawSessionIdentityIsSourceLocal(string(parser.AgentHermes)))
	assert.False(t, rawSessionIdentityIsSourceLocal(string(parser.AgentClaude)))
}

func TestMatchRawParityCandidates(t *testing.T) {
	legacy := []rawParityCandidate{
		{ID: "claude:1", PublicID: "claude:1", Agent: "claude", Machine: "m1"},
		{ID: "codex:c1", PublicID: "codex:c1", Agent: "codex", Machine: "m1"},
		{ID: "remote~claude:2", PublicID: "remote~claude:2", Agent: "claude", Machine: "m1"},
		{ID: "piebald:1", PublicID: "piebald:1", Agent: string(parser.AgentPiebald), Machine: "m1"},
		{ID: "hermes:h1", PublicID: "hermes:h1", Agent: string(parser.AgentHermes), Machine: "m1"},
		{ID: "claude:ambig", PublicID: "claude:ambig", Agent: "claude", Machine: "m1"},
		{ID: "claude:only-legacy", PublicID: "claude:only-legacy", Agent: "claude", Machine: "m1"},
	}
	hosted := []rawParityCandidate{
		{ID: "raw-1", PublicID: "claude:1", Agent: "claude", Group: "g1", MemberIDs: []string{"claude:1"}, Devices: []string{"d1"}},
		{ID: "raw-c1", PublicID: "codex:c1", Agent: "codex", Group: "gc1", MemberIDs: []string{"codex:c1"}, Devices: []string{"d1"}},
		{ID: "raw-2", PublicID: "claude:2", Agent: "claude", Group: "g2", MemberIDs: []string{"claude:2"}, Devices: []string{"d1"}},
		{ID: "raw-p1", PublicID: "piebald:1~source-x", Agent: string(parser.AgentPiebald), Group: "gp1", MemberIDs: []string{"piebald:1"}, Devices: []string{"d1"}, SourceLocal: rawSessionIdentityIsSourceLocal(string(parser.AgentPiebald))},
		{ID: "raw-h1", PublicID: "hermes:h1~source-y", Agent: string(parser.AgentHermes), Group: "gh1", MemberIDs: []string{"hermes:h1"}, Devices: []string{"d1"}, SourceLocal: rawSessionIdentityIsSourceLocal(string(parser.AgentHermes))},
		{ID: "raw-a1", PublicID: "claude:ambig~b1", Agent: "claude", Group: "ga1", MemberIDs: []string{"claude:ambig"}, Devices: []string{"d1"}},
		{ID: "raw-a2", PublicID: "claude:ambig~b2", Agent: "claude", Group: "ga1", MemberIDs: []string{"claude:ambig"}, Devices: []string{"d2"}},
		{ID: "raw-only", PublicID: "claude:only-raw", Agent: "claude", Group: "go", MemberIDs: []string{"claude:only-raw"}, Devices: []string{"d1"}},
	}

	// Unscoped: remote~claude:2 stays legacy_only, piebald:1 and hermes:h1 are unmatchable, ambig has 2 raw branches.
	unscoped := matchRawParityCandidates(legacy, hosted, false)
	counts := map[string]int{}
	for _, m := range unscoped {
		counts[m.Class]++
	}
	assert.Equal(t, map[string]int{
		"equal":       2, // claude:1 and codex:c1
		"legacy_only": 2, // remote~claude:2 and claude:only-legacy
		"hosted_only": 2, // raw-2 and raw-only
		"unmatchable": 2, // piebald:1 and hermes:h1
		"ambiguous":   1, // claude:ambig
	}, counts)

	// Scoped to one machine + one device: piebald:1, hermes:h1, and host-prefixed remote~claude:2 can pair.
	scoped := matchRawParityCandidates(legacy, hosted, true)
	scopedCounts := map[string]int{}
	for _, m := range scoped {
		scopedCounts[m.Class]++
	}
	assert.Equal(t, map[string]int{
		"equal":       5, // claude:1, codex:c1, remote~claude:2, piebald:1, hermes:h1
		"legacy_only": 1, // claude:only-legacy
		"hosted_only": 1, // raw-only
		"ambiguous":   1, // claude:ambig (still 2 raw branches)
	}, scopedCounts)
}

func TestCompareRawParityScopedHostPrefixSourceSessionID(t *testing.T) {
	t.Run("scoped match strips only the matched host prefix from legacy source and fork source IDs", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		legacy.Session.ID = "laptop-a~sess-1"
		legacy.Session.SourceSessionID = "laptop-a~sess-1"
		legacy.Session.ForkedFromSessionID = "laptop-a~fork-src"
		legacy.Friction[0].Title = "[friction/correction] laptop-a~sess-1: retried twice"
		legacy.Friction[0].Fingerprint = friction.FingerprintTitle(legacy.Friction[0].Title)
		hosted.Session.ID = "raw-row-abc"
		hosted.Session.SourceSessionID = "sess-1"
		hosted.Session.ForkedFromSessionID = "fork-src"
		hosted.RawLinks = append(hosted.RawLinks, rawParityLink{
			Kind: "forked_from", Ordinal: -1, CallIndex: -1, EventIndex: -1,
			TargetAlias: "fork-src", Targets: []string{"raw-fork-src"},
		})
		hosted.Friction[0].Title = "[friction/correction] raw-row-abc: retried twice"
		hosted.Friction[0].Fingerprint = friction.FingerprintTitle(hosted.Friction[0].Title)
		rawToLegacy := sampleRawToLegacyMap()
		rawToLegacy["raw-fork-src"] = "laptop-a~fork-src"

		diff, err := compareRawParitySnapshots(legacy, hosted, rawToLegacy, true)
		require.NoError(t, err)
		assert.Empty(t, diff.Differing)
	})

	t.Run("scoped match preserves genuine source_session_id differences", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		legacy.Session.ID = "laptop-a~sess-1"
		legacy.Session.SourceSessionID = "laptop-a~different-id"
		legacy.Friction[0].Title = "[friction/correction] laptop-a~sess-1: retried twice"
		legacy.Friction[0].Fingerprint = friction.FingerprintTitle(legacy.Friction[0].Title)
		hosted.Session.ID = "raw-row-abc"
		hosted.Session.SourceSessionID = "sess-1"
		hosted.Friction[0].Title = "[friction/correction] raw-row-abc: retried twice"
		hosted.Friction[0].Fingerprint = friction.FingerprintTitle(hosted.Friction[0].Title)

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), true)
		require.NoError(t, err)
		assert.Equal(t, []string{"sessions.source_session_id"}, diff.Differing)
	})

	t.Run("scoped match does not strip an unrelated host prefix", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		legacy.Session.ID = "laptop-a~sess-1"
		legacy.Session.SourceSessionID = "other-host~sess-1"
		legacy.Friction[0].Title = "[friction/correction] laptop-a~sess-1: retried twice"
		legacy.Friction[0].Fingerprint = friction.FingerprintTitle(legacy.Friction[0].Title)
		hosted.Session.ID = "raw-row-abc"
		hosted.Session.SourceSessionID = "sess-1"
		hosted.Friction[0].Title = "[friction/correction] raw-row-abc: retried twice"
		hosted.Friction[0].Fingerprint = friction.FingerprintTitle(hosted.Friction[0].Title)

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), true)
		require.NoError(t, err)
		assert.Equal(t, []string{"sessions.source_session_id"}, diff.Differing)
	})

	t.Run("unscoped comparison keeps host prefix on source_session_id", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		legacy.Session.ID = "laptop-a~sess-1"
		legacy.Session.SourceSessionID = "laptop-a~sess-1"
		legacy.Friction[0].Title = "[friction/correction] laptop-a~sess-1: retried twice"
		legacy.Friction[0].Fingerprint = friction.FingerprintTitle(legacy.Friction[0].Title)
		hosted.Session.ID = "raw-row-abc"
		hosted.Session.SourceSessionID = "sess-1"
		hosted.Friction[0].Title = "[friction/correction] raw-row-abc: retried twice"
		hosted.Friction[0].Fingerprint = friction.FingerprintTitle(hosted.Friction[0].Title)

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"sessions.source_session_id"}, diff.Differing)
	})
}

func TestCompareRawParityFrictionTitleAndFingerprint(t *testing.T) {
	t.Run("session-dependent finding fails when title or fingerprint is missing or wrong", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*db.FrictionFinding)
			want   []string
		}{
			{
				name: "missing title and fingerprint",
				mutate: func(f *db.FrictionFinding) {
					f.Title = ""
					f.Fingerprint = ""
				},
				want: []string{"friction_findings.fingerprint", "friction_findings.title"},
			},
			{
				name: "wrong embedded session ID",
				mutate: func(f *db.FrictionFinding) {
					f.Title = "[friction/correction] wrong-session: retried twice"
					f.Fingerprint = friction.FingerprintTitle(f.Title)
				},
				want: []string{"friction_findings.fingerprint", "friction_findings.title"},
			},
			{
				name: "wrong title suffix with matching hash",
				mutate: func(f *db.FrictionFinding) {
					f.Title = "[friction/correction] raw-row-abc: different text"
					f.Fingerprint = friction.FingerprintTitle(f.Title)
				},
				want: []string{"friction_findings.fingerprint", "friction_findings.title"},
			},
			{
				name: "corrupted fingerprint",
				mutate: func(f *db.FrictionFinding) {
					f.Fingerprint = "fl1:0000"
				},
				want: []string{"friction_findings.fingerprint"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				legacy := sampleRawParitySnapshot()
				hosted := sampleRawParitySnapshot()
				hosted.Session.ID = "raw-row-abc"
				hosted.Friction[0].Title = "[friction/correction] raw-row-abc: retried twice"
				hosted.Friction[0].Fingerprint = friction.FingerprintTitle(hosted.Friction[0].Title)
				tc.mutate(&hosted.Friction[0])

				diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
				require.NoError(t, err)
				assert.Equal(t, tc.want, diff.Differing)
			})
		}
	})

	t.Run("error and workaround titles and fingerprints compare directly", func(t *testing.T) {
		for _, kind := range []friction.Kind{friction.KindError, friction.KindWorkaround} {
			t.Run(string(kind), func(t *testing.T) {
				title := "[friction/" + string(kind) + "] Bash: exit 1"
				fp := friction.FingerprintTitle(title)

				legacy := sampleRawParitySnapshot()
				hosted := sampleRawParitySnapshot()
				hosted.Session.ID = "raw-row-abc"
				legacy.Friction[0].Kind = string(kind)
				legacy.Friction[0].Title = title
				legacy.Friction[0].Fingerprint = fp
				hosted.Friction[0].Kind = string(kind)
				hosted.Friction[0].Title = title
				hosted.Friction[0].Fingerprint = fp

				diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
				require.NoError(t, err)
				assert.Empty(t, diff.Differing)

				hosted.Friction[0].Title = "[friction/" + string(kind) + "] Bash: other"
				diff, err = compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
				require.NoError(t, err)
				assert.Equal(t, []string{"friction_findings.title"}, diff.Differing)

				hosted.Friction[0].Title = title
				hosted.Friction[0].Fingerprint = "fl1:wrong"
				diff, err = compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
				require.NoError(t, err)
				assert.Equal(t, []string{"friction_findings.fingerprint"}, diff.Differing)
			})
		}
	})

	t.Run("masked session-dependent finding with unmasked fingerprint passes parity across physical IDs", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		hosted.Session.ID = "raw-row-abc"
		legacy.Session.ParentSessionID, legacy.Session.RelationshipType, legacy.RawLinks, legacy.PlanUsage = nil, "", nil, nil
		hosted.Session.ParentSessionID, hosted.Session.RelationshipType, hosted.RawLinks, hosted.PlanUsage = nil, "", nil, nil

		rawSecret := "AKIA9X8W7V6U5T4S3R2Q"
		frustrationMsg := "wtf why is this still broken with " + rawSecret
		msgs := []db.Message{{
			Ordinal:   0,
			Role:      "user",
			Content:   frustrationMsg,
			Timestamp: "2026-06-01T12:00:00Z",
		}}
		legacy.Messages = msgs
		hosted.Messages = msgs

		legacyU, err := ingest.ComputeSessionFriction(legacy.Session, legacy.Messages, legacy.Session.ContextPressureMax, ingest.FrictionOptions{})
		require.NoError(t, err)
		hostedU, err := ingest.ComputeSessionFriction(hosted.Session, hosted.Messages, hosted.Session.ContextPressureMax, ingest.FrictionOptions{})
		require.NoError(t, err)
		require.Len(t, legacyU.Findings, 1)
		require.Len(t, hostedU.Findings, 1)
		require.Equal(t, string(friction.KindFrustration), legacyU.Findings[0].Kind)

		legacy.Session.FrictionRulesVersion = legacyU.RulesVersion
		legacy.Session.FrictionCount = len(legacyU.Findings)
		legacy.Friction = legacyU.Findings
		hosted.Session.FrictionRulesVersion = hostedU.RulesVersion
		hosted.Session.FrictionCount = len(hostedU.Findings)
		hosted.Friction = hostedU.Findings

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Empty(t, diff.Differing)

		// Replacing hosted fingerprint with 64 zeroes must fail parity.
		hosted.Friction[0].Fingerprint = "fl1:" + strings.Repeat("0", 64)
		diff, err = compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"friction_findings.fingerprint"}, diff.Differing)

		// Copying the legacy fingerprint across distinct physical session IDs must fail parity.
		hosted.Friction[0].Fingerprint = legacy.Friction[0].Fingerprint
		diff, err = compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"friction_findings.fingerprint"}, diff.Differing)

		// A malformed fingerprint on a masked finding must still fail parity.
		hosted.Friction[0].Fingerprint = "fl1:0000"
		diff, err = compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"friction_findings.fingerprint"}, diff.Differing)

		// Hashing the masked title on only one side must also fail parity.
		hosted.Friction[0].Fingerprint = friction.FingerprintTitle(hosted.Friction[0].Title)
		diff, err = compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"friction_findings.fingerprint"}, diff.Differing)
	})

	t.Run("ansi-split credential after rune 76 puts ellipsis outside title but still validates fingerprints", func(t *testing.T) {
		for _, prefixLen := range []int{75, 76} {
			t.Run(fmt.Sprintf("prefix_%d", prefixLen), func(t *testing.T) {
				legacy := sampleRawParitySnapshot()
				hosted := sampleRawParitySnapshot()
				hosted.Session.ID = "raw-row-abc"
				legacy.Session.ParentSessionID, legacy.Session.RelationshipType, legacy.RawLinks, legacy.PlanUsage = nil, "", nil, nil
				hosted.Session.ParentSessionID, hosted.Session.RelationshipType, hosted.RawLinks, hosted.PlanUsage = nil, "", nil, nil

				// Prefix starts with a frustration marker and ends with a space
				// so the ANSI-split key matches on a word boundary; at 76 runes
				// the masking ellipsis lands at rune 81 (outside the 80-rune title).
				prefix := "wtf " + strings.Repeat("a", prefixLen-5) + " "
				msgText := prefix + "AK[0mIA9X8W7V6U5T4S3R2Q"
				msgs := []db.Message{{
					Ordinal: 0, Role: "user", Content: msgText, Timestamp: "2026-06-01T12:00:00Z",
				}}
				legacy.Messages = msgs
				hosted.Messages = msgs

				legacyU, err := ingest.ComputeSessionFriction(legacy.Session, legacy.Messages, legacy.Session.ContextPressureMax, ingest.FrictionOptions{})
				require.NoError(t, err)
				hostedU, err := ingest.ComputeSessionFriction(hosted.Session, hosted.Messages, hosted.Session.ContextPressureMax, ingest.FrictionOptions{})
				require.NoError(t, err)
				require.Len(t, legacyU.Findings, 1)
				require.Len(t, hostedU.Findings, 1)
				require.NotEqual(t, legacyU.Findings[0].Fingerprint, friction.FingerprintTitle(legacyU.Findings[0].Title))
				if prefixLen == 76 {
					require.NotContains(t, legacyU.Findings[0].Title, "…")
				} else {
					require.Contains(t, legacyU.Findings[0].Title, "…")
				}

				legacy.Session.FrictionRulesVersion = legacyU.RulesVersion
				legacy.Session.FrictionCount = len(legacyU.Findings)
				legacy.Friction = legacyU.Findings
				hosted.Session.FrictionRulesVersion = hostedU.RulesVersion
				hosted.Session.FrictionCount = len(hostedU.Findings)
				hosted.Friction = hostedU.Findings

				diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
				require.NoError(t, err)
				assert.Empty(t, diff.Differing, "authentic fingerprints must pass parity")

				hosted.Friction[0].Fingerprint = legacy.Friction[0].Fingerprint
				diff, err = compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
				require.NoError(t, err)
				assert.Equal(t, []string{"friction_findings.fingerprint"}, diff.Differing, "copied legacy fingerprint must fail parity")
			})
		}
	})

	t.Run("duplicate fingerprint across two identical masked-title findings fails parity", func(t *testing.T) {
		legacy := sampleRawParitySnapshot()
		hosted := sampleRawParitySnapshot()
		hosted.Session.ID = "raw-row-abc"
		legacy.Session.ParentSessionID, legacy.Session.RelationshipType, legacy.RawLinks, legacy.PlanUsage = nil, "", nil, nil
		hosted.Session.ParentSessionID, hosted.Session.RelationshipType, hosted.RawLinks, hosted.PlanUsage = nil, "", nil, nil

		// Two edit-churn findings starting on the same message ordinal whose
		// masked titles match (same prefix and same 4-char suffix after
		// redaction) must keep their own distinct fingerprints.
		secretA := "AKIA1111222233339999"
		secretB := "AKIA4444555566669999"
		pathA := "/tmp/cfg-" + secretA + ".env"
		pathB := "/tmp/cfg-" + secretB + ".env"
		var msgs []db.Message
		for i := range 6 {
			msgs = append(msgs, db.Message{
				Ordinal: i, Role: "assistant", Content: "[Edit]", HasToolUse: true,
				Timestamp: fmt.Sprintf("2026-06-01T12:00:%02dZ", i),
				ToolCalls: []db.ToolCall{
					{
						ToolUseID: fmt.Sprintf("a-%d", i), ToolName: "Edit", Category: "Edit",
						FilePath: pathA, InputJSON: fmt.Sprintf(`{"file_path":%q,"old_string":"a%d"}`, pathA, i), CallIndex: 0,
					},
					{
						ToolUseID: fmt.Sprintf("b-%d", i), ToolName: "Edit", Category: "Edit",
						FilePath: pathB, InputJSON: fmt.Sprintf(`{"file_path":%q,"old_string":"b%d"}`, pathB, i), CallIndex: 1,
					},
				},
			})
		}
		legacy.Messages = msgs
		hosted.Messages = msgs

		legacyU, err := ingest.ComputeSessionFriction(legacy.Session, legacy.Messages, legacy.Session.ContextPressureMax, ingest.FrictionOptions{})
		require.NoError(t, err)
		hostedU, err := ingest.ComputeSessionFriction(hosted.Session, hosted.Messages, hosted.Session.ContextPressureMax, ingest.FrictionOptions{})
		require.NoError(t, err)
		require.Len(t, legacyU.Findings, 2)
		require.Len(t, hostedU.Findings, 2)
		require.Equal(t, hostedU.Findings[0].MessageOrdinal, hostedU.Findings[1].MessageOrdinal)
		require.Equal(t, hostedU.Findings[0].Title, hostedU.Findings[1].Title)
		require.NotEqual(t, hostedU.Findings[0].Fingerprint, hostedU.Findings[1].Fingerprint)

		legacy.Session.FrictionRulesVersion = legacyU.RulesVersion
		legacy.Session.FrictionCount = len(legacyU.Findings)
		legacy.Friction = legacyU.Findings
		hosted.Session.FrictionRulesVersion = hostedU.RulesVersion
		hosted.Session.FrictionCount = len(hostedU.Findings)
		hosted.Friction = hostedU.Findings

		diff, err := compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Empty(t, diff.Differing)

		hosted.Friction[1].Fingerprint = hosted.Friction[0].Fingerprint
		diff, err = compareRawParitySnapshots(legacy, hosted, sampleRawToLegacyMap(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"friction_findings.fingerprint"}, diff.Differing)
	})
}

func TestRawParityReportPassesRejectsVacuousAndOneSided(t *testing.T) {
	base := RawParityReport{
		Counts:    RawParityCounts{Equal: 2},
		Readiness: []RawParityReadiness{{Device: "d1", Provider: "claude", Projected: 1}},
	}
	assert.True(t, base.Passes())

	for _, tc := range []struct {
		name   string
		mutate func(*RawParityReport)
	}{
		{"zero matched sessions", func(r *RawParityReport) { r.Counts.Equal = 0 }},
		{"disjoint one-sided histories", func(r *RawParityReport) { r.Counts.Equal = 0; r.Counts.LegacyOnly = 1; r.Counts.HostedOnly = 1 }},
		{"legacy only present", func(r *RawParityReport) { r.Counts.LegacyOnly = 1 }},
		{"hosted only present", func(r *RawParityReport) { r.Counts.HostedOnly = 1 }},
		{"differs present", func(r *RawParityReport) { r.Counts.Differs = 1 }},
		{"ambiguous present", func(r *RawParityReport) { r.Counts.Ambiguous = 1 }},
		{"unmatchable present", func(r *RawParityReport) { r.Counts.Unmatchable = 1 }},
		{"unstable corpus", func(r *RawParityReport) { r.Unstable = true }},
		{"no projected heads", func(r *RawParityReport) { r.Readiness = nil }},
		{"pending head", func(r *RawParityReport) { r.Readiness[0].Pending = 1 }},
		{"failed head", func(r *RawParityReport) { r.Readiness[0].Failed = 1 }},
		{"unsupported head", func(r *RawParityReport) { r.Readiness[0].Unsupported = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := base
			r.Readiness = append([]RawParityReadiness(nil), base.Readiness...)
			tc.mutate(&r)
			assert.False(t, r.Passes())
		})
	}
}

func TestRawProjectionIdentitySeparatesAntigravityCLIInstances(t *testing.T) {
	session := db.Session{ID: "antigravity-cli:conv-1", Agent: string(parser.AgentAntigravityCLI), SourceSessionID: "conv-1"}
	first := rawsync.CanonicalManifest{Manifest: rawsync.Manifest{Provider: parser.AgentAntigravityCLI, ConfiguredRootID: "root-a", SourceKey: "/t3/aaaa/antigravity-acp/conversations/conv-1.db"}}
	second := first
	second.Manifest.SourceKey = "/t3/bbbb/antigravity-acp/conversations/conv-1.db"
	firstGroup, _ := rawGroupID(first, session)
	secondGroup, _ := rawGroupID(second, session)
	assert.NotEqual(t, firstGroup, secondGroup)
	assert.NotEqual(t, rawBaseAlias(first, session), rawBaseAlias(second, session))
}

func TestRawProjectionIdentityPreservesMigratedAntigravityConversation(t *testing.T) {
	session := db.Session{ID: "antigravity-cli:conv-1", Agent: string(parser.AgentAntigravityCLI), SourceSessionID: "conv-1"}
	legacy := rawsync.CanonicalManifest{Manifest: rawsync.Manifest{Provider: parser.AgentAntigravityCLI, ConfiguredRootID: "root-a", SourceKey: "/instances/a/conversations/conv-1.pb"}}
	migrated := legacy
	migrated.Manifest.SourceKey = "/instances/a/conversations/conv-1.db"
	legacyGroup, _ := rawGroupID(legacy, session)
	migratedGroup, _ := rawGroupID(migrated, session)
	assert.Equal(t, legacyGroup, migratedGroup, "an uploaded protobuf and its SQLite replacement must share one hosted conversation")
	assert.Equal(t, rawBaseAlias(legacy, session), rawBaseAlias(migrated, session))
}
