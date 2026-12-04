package tool_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/VictorNaniii/harnesskit-go/session"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

var _ tool.ArtifactReader = (*session.MemArtifactStore)(nil)

func TestArtifactToolsLifecycle(t *testing.T) {
	ctx := context.Background()
	store := session.NewMemArtifactStore()

	if _, err := tool.NewArtifactSliceTool(nil, 0); err == nil {
		t.Fatal("expected nil store error from NewArtifactSliceTool")
	}
	if _, err := tool.NewArtifactGrepTool(nil, 0); err == nil {
		t.Fatal("expected nil store error from NewArtifactGrepTool")
	}
	if err := tool.RegisterArtifactTools(nil, store); err == nil {
		t.Fatal("expected nil registry error from RegisterArtifactTools")
	}

	payload := strings.Join([]string{
		"line one setup",
		"WARN: slow response",
		"line three ok",
		"FAIL: test alpha failed",
		"detail stack A",
		"line six ok",
		"line seven ok",
		"fail: test beta failed",
		"line nine ok",
		"line ten end",
	}, "\n") + "\n"

	meta, err := store.Put(ctx, []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	emptyMeta, err := store.Put(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	reg := tool.NewRegistry()
	if err := tool.RegisterArtifactTools(reg, store); err != nil {
		t.Fatal(err)
	}
	manifest := reg.Compile()
	for _, d := range []tool.Dialect{tool.DialectNeutral, tool.DialectAnthropic, tool.DialectOpenAIStrict, tool.DialectGemini} {
		specs := manifest.Specs(d)
		if len(specs) != 2 {
			t.Fatalf("dialect %v expected 2 specs, got %d", d, len(specs))
		}
	}

	sliceEntry, ok := manifest.Get("artifact_slice")
	if !ok || sliceEntry.EffectKind() != tool.EffectRead || sliceEntry.Replay() != tool.ReplaySafe {
		t.Fatalf("unexpected artifact_slice metadata: ok=%v entry=%+v", ok, sliceEntry)
	}
	reads, writes := sliceEntry.Keys(json.RawMessage(`{"artifact_id":"` + meta.ID + `"}`))
	if len(reads) != 1 || reads[0] != "artifact:"+meta.ID || len(writes) != 0 {
		t.Fatalf("unexpected effect keys: reads=%v writes=%v", reads, writes)
	}

	// Normal slice with end clamping.
	res, err := sliceEntry.Execute(ctx, json.RawMessage(`{"artifact_id":"`+meta.ID+`","start_line":8,"end_line":99}`))
	if err != nil || res.IsError {
		t.Fatalf("slice failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Text, "lines 8-10 of 10") || !strings.Contains(res.Text, "10: line ten end") {
		t.Fatalf("unexpected slice output:\n%s", res.Text)
	}

	// Empty artifact returns clean message.
	emptyRes, err := sliceEntry.Execute(ctx, json.RawMessage(`{"artifact_id":"`+emptyMeta.ID+`"}`))
	if err != nil || emptyRes.IsError || !strings.Contains(emptyRes.Text, "empty (0 lines)") {
		t.Fatalf("unexpected empty slice result: res=%+v err=%v", emptyRes, err)
	}

	// Invalid line range and missing artifact produce recoverable model errors (IsError=true, err=nil).
	badRange, err := sliceEntry.Execute(ctx, json.RawMessage(`{"artifact_id":"`+meta.ID+`","start_line":5,"end_line":2}`))
	if err != nil || !badRange.IsError {
		t.Fatalf("expected recoverable invalid range error, got res=%+v err=%v", badRange, err)
	}
	missingRes, err := sliceEntry.Execute(ctx, json.RawMessage(`{"artifact_id":"missing_id"}`))
	if err != nil || !missingRes.IsError {
		t.Fatalf("expected recoverable missing artifact error, got res=%+v err=%v", missingRes, err)
	}

	// Byte-capped slice preserves truncation note without exceeding maxBytes or splitting UTF-8 runes.
	cappedSlice, err := tool.NewArtifactSliceTool(store, 110)
	if err != nil {
		t.Fatal(err)
	}
	cappedRes, err := cappedSlice.Execute(ctx, json.RawMessage(`{"artifact_id":"`+meta.ID+`","start_line":1,"end_line":10}`))
	if err != nil || cappedRes.IsError || len(cappedRes.Text) > 110 || !strings.Contains(cappedRes.Text, "[truncated at max_bytes=110") {
		t.Fatalf("expected bounded capped slice note, got len=%d res=%+v err=%v", len(cappedRes.Text), cappedRes, err)
	}

	utf8Meta, err := store.Put(ctx, []byte(strings.Repeat("\u00e9", 60)+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	utf8Slice, err := tool.NewArtifactSliceTool(store, 115)
	if err != nil {
		t.Fatal(err)
	}
	utf8Res, err := utf8Slice.Execute(ctx, json.RawMessage(`{"artifact_id":"`+utf8Meta.ID+`","start_line":1,"end_line":1}`))
	if err != nil || utf8Res.IsError || len(utf8Res.Text) > 115 || !utf8.ValidString(utf8Res.Text) || !strings.Contains(utf8Res.Text, "[truncated at max_bytes=115") {
		t.Fatalf("expected valid UTF-8 bounded slice, got valid=%v len=%d text=%q err=%v", utf8.ValidString(utf8Res.Text), len(utf8Res.Text), utf8Res.Text, err)
	}

	// Grep with CaseInsensitive, overlapping context merging, and "--" hunk separator.
	grepEntry, ok := manifest.Get("artifact_grep")
	if !ok || grepEntry.EffectKind() != tool.EffectRead || grepEntry.Replay() != tool.ReplaySafe {
		t.Fatalf("unexpected artifact_grep metadata: ok=%v entry=%+v", ok, grepEntry)
	}
	grepRes, err := grepEntry.Execute(ctx, json.RawMessage(`{"artifact_id":"`+meta.ID+`","pattern":"fail","case_insensitive":true,"context_lines":1}`))
	if err != nil || grepRes.IsError {
		t.Fatalf("grep failed: res=%+v err=%v", grepRes, err)
	}
	if !strings.Contains(grepRes.Text, "matches (2):") || !strings.Contains(grepRes.Text, "\n--\n") || !strings.Contains(grepRes.Text, "8: fail: test beta failed") {
		t.Fatalf("unexpected grep output:\n%s", grepRes.Text)
	}

	// Overlapping context window merges without duplicate lines.
	mergedRes, err := grepEntry.Execute(ctx, json.RawMessage(`{"artifact_id":"`+meta.ID+`","pattern":"warn|fail","case_insensitive":true,"context_lines":1}`))
	if err != nil || mergedRes.IsError {
		t.Fatalf("merged grep failed: res=%+v err=%v", mergedRes, err)
	}
	if count := strings.Count(mergedRes.Text, "3- line three ok"); count != 1 {
		t.Fatalf("expected overlapping context line 3 once, got %d:\n%s", count, mergedRes.Text)
	}

	// MaxMatches cap and invalid regex recovery.
	cappedGrep, err := tool.NewArtifactGrepTool(store, 1)
	if err != nil {
		t.Fatal(err)
	}
	cappedGrepRes, err := cappedGrep.Execute(ctx, json.RawMessage(`{"artifact_id":"`+meta.ID+`","pattern":"line"}`))
	if err != nil || cappedGrepRes.IsError || !strings.Contains(cappedGrepRes.Text, "[truncated at max_matches=1]") {
		t.Fatalf("expected capped grep output, got res=%+v err=%v", cappedGrepRes, err)
	}

	badRegexRes, err := grepEntry.Execute(ctx, json.RawMessage(`{"artifact_id":"`+meta.ID+`","pattern":"[unclosed"}`))
	if err != nil || !badRegexRes.IsError {
		t.Fatalf("expected recoverable bad regex error, got res=%+v err=%v", badRegexRes, err)
	}
}
