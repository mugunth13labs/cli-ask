package cli

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestChatUIBasicsAndDeadlockFree(t *testing.T) {
	cfg := &Config{
		Model:  "test-model",
		APIKey: "test-key",
	}
	session := &Session{
		ID:       "test-session",
		Messages: []Message{},
	}
	opts := QueryOptions{}

	chat := NewChatUI(cfg, session, opts, "first line", 80, 24)

	// Verify initial prompt loaded
	if len(chat.PromptLines) != 1 || chat.PromptLines[0] != "first line" {
		t.Fatalf("unexpected prompt lines: %v", chat.PromptLines)
	}

	// Press Enter (13) to create second line
	chat.HandleKey([]byte{13})
	// Type "second line"
	for _, b := range []byte("second line") {
		chat.HandleKey([]byte{b})
	}

	if len(chat.PromptLines) != 2 || chat.PromptLines[1] != "second line" {
		t.Fatalf("expected 2 prompt lines, got: %v", chat.PromptLines)
	}

	// Test render callback during streaming without deadlocking
	renderCount := 0
	var renderMu sync.Mutex
	chat.OnNeedRender = func() {
		renderMu.Lock()
		defer renderMu.Unlock()
		renderCount++
		// Crucial: RenderRow and CursorPosition must acquire chat.mu without deadlock!
		for r := 0; r < 24; r++ {
			_ = chat.RenderRow(r)
		}
		_, _ = chat.CursorPosition()
	}

	// Simulate streaming tokens from background goroutine
	done := make(chan bool)
	go func() {
		for i := 0; i < 20; i++ {
			chat.mu.Lock()
			chat.StreamContent.WriteString(" token")
			chat.rebuildReversedLines()
			renderFn := chat.OnNeedRender
			chat.mu.Unlock()

			if renderFn != nil {
				renderFn()
			}
			time.Sleep(2 * time.Millisecond)
		}
		done <- true
	}()

	select {
	case <-done:
		// Success, no deadlock!
	case <-time.After(2 * time.Second):
		t.Fatal("DEADLOCK DETECTED during streaming token render!")
	}

	// Test mouse interactions
	chat.HandleClick(5, 5) // Click in history
	chat.HandleDrag(15, 6, 80)
	selected := chat.FinishSelection()
	_ = selected

	// Populate a turn in history for selection tests
	chat.Turns = append(chat.Turns, ChatTurn{Role: "assistant", Content: "line one\nline two"})
	chat.rebuildReversedLines()

	// Test Ctrl+X with selection active (copies selection, does not quit)
	chat.Selecting = true
	chat.SelStartR = 1 // line one
	chat.SelStartC = 0
	chat.SelEndR = 2 // line two
	chat.SelEndC = 8
	shouldExit := chat.HandleKey([]byte{0x18}) // Ctrl+X
	if shouldExit {
		t.Fatal("Ctrl+X should not exit")
	}

	// Verify \n included in multiline selection
	text := chat.GetSelectedText()
	if !strings.Contains(text, "\n") {
		t.Fatalf("expected multiline selection to contain newline, got: %q", text)
	}

	// Test Ctrl+C quits when not streaming
	shouldExit = chat.HandleKey([]byte{0x03}) // Ctrl+C
	if !shouldExit {
		t.Fatal("Ctrl+C should signal exit when not streaming")
	}
}

func TestPromptComposerWordWrappingAndNoPrefix(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "hello world", 20, 10)

	// Verify no ">>> " or "... " prefix rendered
	renderedRow0 := chat.RenderRow(0)
	if strings.Contains(renderedRow0, ">>>") || strings.Contains(renderedRow0, "...") {
		t.Fatalf("expected prompt row to NOT contain '>>>' or '...', got: %q", renderedRow0)
	}
	if !strings.Contains(renderedRow0, "hello world") {
		t.Fatalf("expected prompt row to contain 'hello world', got: %q", renderedRow0)
	}

	// Verify cursor starts at column 11 with no +4 offset
	row, col := chat.CursorPosition()
	if row != 0 || col != 11 {
		t.Fatalf("expected cursor at (0, 11), got (%d, %d)", row, col)
	}

	// Type a long sentence that should soft word wrap at width 20
	chat.PromptLines = []string{"the quick brown fox jumps over the lazy dog"}
	chat.PromptCol = len([]rune(chat.PromptLines[0]))
	vis := chat.getVisualPromptLines(20)
	if len(vis) < 2 {
		t.Fatalf("expected visual wrapping into >= 2 lines, got %d lines: %+v", len(vis), vis)
	}

	// Cursor on visual line
	visRow, visCol := chat.cursorToVis(vis)
	if visRow != len(vis)-1 {
		t.Fatalf("expected cursor on last visual row %d, got %d", len(vis)-1, visRow)
	}
	_ = visCol
}

func TestPromptComposerMultilinePasteAndNewlines(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 40, 10)

	// Simulate pressing Enter via \r\n (2-byte sequence)
	chat.HandleKey([]byte("line1"))
	chat.HandleKey([]byte("\r\n"))
	chat.HandleKey([]byte("line2"))
	if len(chat.PromptLines) != 2 || chat.PromptLines[0] != "line1" || chat.PromptLines[1] != "line2" {
		t.Fatalf("expected 2 lines after \\r\\n Enter, got: %v", chat.PromptLines)
	}

	// Simulate multiline paste buffer with embedded \n and \r\n
	pasteBuf := []byte("pasted1\npasted2\r\npasted3")
	chat.PromptLines = []string{""}
	chat.PromptRow = 0
	chat.PromptCol = 0
	chat.HandleKey(pasteBuf)

	if len(chat.PromptLines) != 3 {
		t.Fatalf("expected 3 lines after multiline paste, got %d: %v", len(chat.PromptLines), chat.PromptLines)
	}
	if chat.PromptLines[0] != "pasted1" || chat.PromptLines[1] != "pasted2" || chat.PromptLines[2] != "pasted3" {
		t.Fatalf("unexpected pasted lines content: %v", chat.PromptLines)
	}
}

func TestModelResponseBarLeanAndTimestampOnly(t *testing.T) {
	cfg := &Config{Model: "my-custom-model", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 50, 15)

	chat.Turns = append(chat.Turns, ChatTurn{
		Role:      "assistant",
		Content:   "Here is the answer.",
		Timestamp: "16:45:00",
	})
	chat.rebuildReversedLines()

	if len(chat.ReversedLines) == 0 {
		t.Fatal("expected reversed lines to be populated")
	}

	// Check top banner line
	topBanner := chat.ReversedLines[0]
	if !topBanner.IsBanner || topBanner.BannerKind != "LEAN_LINE" {
		t.Fatalf("expected top banner to be LEAN_LINE, got: %+v", topBanner)
	}
	if !strings.Contains(topBanner.Text, "16:45:00") {
		t.Fatalf("expected banner to contain timestamp '16:45:00', got: %q", topBanner.Text)
	}
	if strings.Contains(topBanner.Text, "my-custom-model") || strings.Contains(topBanner.Text, "ask [") {
		t.Fatalf("expected model name to NOT appear in response bar, got: %q", topBanner.Text)
	}

	// Verify no end line exists in the turn
	for _, l := range chat.ReversedLines {
		if l.IsBanner && l.Text == strings.Repeat("─", 48) {
			t.Fatalf("expected NO end line in response turn, but found: %+v", l)
		}
	}
}

func TestStreamingStaticGeneratingLabel(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 50, 15)

	chat.IsStreaming = true
	chat.StreamContent.WriteString("Hello stream")
	chat.rebuildReversedLines()

	if len(chat.ReversedLines) == 0 {
		t.Fatal("expected reversed lines to be populated during streaming")
	}

	topBanner := chat.ReversedLines[0]
	if !topBanner.IsBanner || topBanner.BannerKind != "LEAN_LINE" {
		t.Fatalf("expected top banner to be LEAN_LINE, got: %+v", topBanner)
	}
	if !strings.Contains(topBanner.Text, "generating") {
		t.Fatalf("expected banner to contain 'generating', got: %q", topBanner.Text)
	}
	if strings.Contains(topBanner.Text, "generating .") {
		t.Fatalf("expected NO animated dots in generating text, got: %q", topBanner.Text)
	}

	// Verify no bottom border exists
	for _, l := range chat.ReversedLines {
		if l.IsBanner && l.Text == strings.Repeat("─", 48) {
			t.Fatalf("expected NO end line during streaming, but found: %+v", l)
		}
	}
}

func TestUserPromptLeftAlignedAndNoEndLines(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 50, 15)

	chat.Turns = append(chat.Turns, ChatTurn{
		Role:      "user",
		Content:   "What is Go?",
		Timestamp: "19:00:00",
	})
	chat.rebuildReversedLines()

	if len(chat.ReversedLines) == 0 {
		t.Fatal("expected reversed lines for user turn")
	}

	topBanner := chat.ReversedLines[0]
	if !topBanner.IsBanner || topBanner.BannerKind != "USER_LINE" {
		t.Fatalf("expected top banner to be USER_LINE, got: %+v", topBanner)
	}
	if !strings.HasPrefix(topBanner.Text, "─ prompt 19:00:00 ") {
		t.Fatalf("expected left-aligned prompt header '─ prompt 19:00:00 ', got: %q", topBanner.Text)
	}

	// Verify absence of YOU START and YOU END
	for _, l := range chat.ReversedLines {
		if strings.Contains(l.Text, "YOU START") || strings.Contains(l.Text, "YOU END") {
			t.Fatalf("expected no YOU START / YOU END in lines, found: %q", l.Text)
		}
	}
}

func TestPromptBoxSubtleTint(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "tint test", 40, 10)

	row0 := chat.RenderRow(0)
	if !strings.Contains(row0, "\x1b[48;5;17m") {
		t.Fatalf("expected prompt box row 0 to contain midnight navy background tint \\x1b[48;5;17m, got: %q", row0)
	}
}

func TestStandaloneHeaderBarAndExitConfirmation(t *testing.T) {
	// Normal prompt header: shows slash hints
	header := renderStandaloneHeader(100, false, 0, nil)
	if !strings.Contains(header, "ask chat") {
		t.Fatalf("expected header to contain 'ask chat', got: %q", header)
	}
	if !strings.Contains(header, SubmitKeyShortLabel()) || !strings.Contains(header, "/help /btw /clear /exit") {
		t.Fatalf("expected header to contain %q and slash command hints, got: %q", SubmitKeyShortLabel(), header)
	}

	// Exit confirmation header: Yes selected
	confYes := renderStandaloneHeader(80, true, 0, nil)
	if !strings.Contains(confYes, "Exit ask chat?") || !strings.Contains(confYes, "Yes") || !strings.Contains(confYes, "No") {
		t.Fatalf("expected exit confirmation header, got: %q", confYes)
	}

	// Exit confirmation header: No selected
	confNo := renderStandaloneHeader(80, true, 1, nil)
	if !strings.Contains(confNo, "Exit ask chat?") {
		t.Fatalf("expected exit confirmation header, got: %q", confNo)
	}
}

func TestDividerLineQuietInPromptAndKeybindingInHistory(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "hello", 60, 15)

	dividerRow := chat.PromptVisibleLines()
	renderedDivider := chat.RenderRow(dividerRow)

	// In Prompt mode: quiet divider line, no loud hints
	if strings.Contains(renderedDivider, "Down Arrow to Browse") || strings.Contains(renderedDivider, "Ctrl+X to Copy") {
		t.Fatalf("expected quiet divider line in prompt mode, got: %q", renderedDivider)
	}
	if !strings.Contains(renderedDivider, "─ history") {
		t.Fatalf("expected minimal '─ history' indicator, got: %q", renderedDivider)
	}

	// In History mode (not selecting): shows navigation hint on divider line
	chat.ActiveRegion = RegionHistory
	chat.Selecting = false
	renderedInHist := chat.RenderRow(dividerRow)
	if !strings.Contains(renderedInHist, "↑ to prompt") || !strings.Contains(renderedInHist, "Shift+Arrow: select") {
		t.Fatalf("expected navigation hint on divider line in history mode, got: %q", renderedInHist)
	}

	// In History mode (selecting): shows copy hint on divider line
	chat.Selecting = true
	renderedSelecting := chat.RenderRow(dividerRow)
	if !strings.Contains(renderedSelecting, "y/Enter: copy") {
		t.Fatalf("expected copy hint on divider line when selecting, got: %q", renderedSelecting)
	}
}

func TestSlashCommandHelpAndClear(t *testing.T) {
	t.Setenv("ASK_CONFIG_DIR", t.TempDir())
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 60, 15)

	// Test /help
	chat.PromptLines = []string{"/help"}
	chat.submitPrompt()
	if len(chat.Turns) < 2 {
		t.Fatalf("expected user and assistant turns after /help, got: %d", len(chat.Turns))
	}
	helpTurn := chat.Turns[len(chat.Turns)-1]
	if !strings.Contains(helpTurn.Content, "/clear") || !strings.Contains(helpTurn.Content, "/exit") {
		t.Fatalf("unexpected help turn content: %q", helpTurn.Content)
	}
	if strings.Contains(helpTurn.Content, "/model") {
		t.Fatalf("/model should not be listed in help turn content: %q", helpTurn.Content)
	}
}

func TestBatchedArrowKeysDoNotBleed(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "initial", 50, 15)

	// Send batched arrow keys in a single slice (simulating rapid tapping or key repeat)
	batched := []byte("\x1b[A\x1b[A\x1b[D\x1b[D\x1b[C\x1b[B")
	chat.HandleKey(batched)

	// Prompt should NOT contain [A, [D, [C, or [B
	for _, l := range chat.PromptLines {
		if strings.Contains(l, "[A") || strings.Contains(l, "[D") || strings.Contains(l, "[C") || strings.Contains(l, "[B") {
			t.Fatalf("arrow keys bled into prompt composer! PromptLines: %v", chat.PromptLines)
		}
	}

	// Also send application cursor keys (DECCKM mode)
	chat.HandleKey([]byte("\x1bOA\x1bOB\x1bOC\x1bOD"))
	for _, l := range chat.PromptLines {
		if strings.Contains(l, "OA") || strings.Contains(l, "OB") || strings.Contains(l, "OC") || strings.Contains(l, "OD") {
			t.Fatalf("DECCKM arrow keys bled into prompt composer! PromptLines: %v", chat.PromptLines)
		}
	}
}

func TestSoftWrapCopyPreservesParagraph(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 30, 15)

	longPara := "This is a very long response that wraps across multiple visual lines to fit the width."
	chat.Turns = append(chat.Turns, ChatTurn{Role: "assistant", Content: longPara})
	chat.rebuildReversedLines()

	// Verify it wrapped into multiple lines
	if len(chat.ReversedLines) < 3 {
		t.Fatalf("expected at least 3 reversed lines (header + 2 content lines), got %d", len(chat.ReversedLines))
	}

	// Select lines 1 and 2 (the wrapped content lines)
	chat.Selecting = true
	chat.SelStartR = 1
	chat.SelStartC = 0
	chat.SelEndR = 2
	chat.SelEndC = 20

	selected := chat.getSelectedTextLocked()
	// Soft-wrapped lines should NOT have \n between them!
	if strings.Contains(selected, "\n") {
		t.Fatalf("expected soft-wrapped copy to NOT contain artificial hard newlines, got: %q", selected)
	}
	if !strings.Contains(selected, "very long response that wraps") {
		t.Fatalf("expected seamless fluid paragraph, got: %q", selected)
	}
}

func TestYankKeyCopiesInHistory(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 50, 15)

	chat.Turns = append(chat.Turns, ChatTurn{Role: "assistant", Content: "line to yank"})
	chat.rebuildReversedLines()

	chat.ActiveRegion = RegionHistory
	chat.Selecting = true
	chat.SelStartR = 1
	chat.SelStartC = 0
	chat.SelEndR = 1
	chat.SelEndC = 11

	// Press 'y' in history mode
	shouldExit := chat.HandleKey([]byte("y"))
	if shouldExit {
		t.Fatal("pressing 'y' should not exit")
	}

	selected := chat.GetSelectedText()
	if selected != "line to yank" {
		t.Fatalf("expected selected text 'line to yank', got: %q", selected)
	}
}

func TestChatUICtrlShiftCCopy(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 50, 15)

	chat.Turns = append(chat.Turns, ChatTurn{Role: "assistant", Content: "copy test line"})
	chat.rebuildReversedLines()

	// Select text in history
	chat.Selecting = true
	chat.SelStartR = 0
	chat.SelStartC = 0
	chat.SelEndR = 0
	chat.SelEndC = 10

	// Send Ctrl+Shift+C (CSI u \x1b[67;6u)
	shouldExit := chat.HandleKey([]byte("\x1b[67;6u"))
	if shouldExit {
		t.Fatal("Ctrl+Shift+C should not trigger exit")
	}
}

func TestChatUIAlternativeSubmitAndIgnoreRules(t *testing.T) {
	cfg := &Config{Model: "openai/gpt-4o-mini"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 80, 24)

	// 0. Alt+RightArrow (\x1b[1;3C) submits prompt (default submit chord)
	chat.PromptLines = []string{"test alt+rightarrow submit"}
	chat.PromptRow = 0
	chat.PromptCol = len("test alt+rightarrow submit")
	chat.HandleKey([]byte("\x1b[1;3C"))
	if len(chat.Turns) == 0 || chat.Turns[len(chat.Turns)-1].Content != "test alt+rightarrow submit" {
		t.Fatalf("expected turn submitted with Alt+RightArrow, got turns: %+v", chat.Turns)
	}

	// 0b. macOS Alt+RightArrow (\x1b\x1b[C) submits prompt
	chat.PromptLines = []string{"test macos alt+rightarrow submit"}
	chat.PromptRow = 0
	chat.PromptCol = len("test macos alt+rightarrow submit")
	chat.HandleKey([]byte("\x1b\x1b[C"))
	if len(chat.Turns) < 2 || chat.Turns[len(chat.Turns)-1].Content != "test macos alt+rightarrow submit" {
		t.Fatalf("expected turn submitted with macOS Alt+RightArrow, got turns: %+v", chat.Turns)
	}

	// 0c. macOS Terminal.app Option+RightArrow (\x1bf) submits prompt
	chat.PromptLines = []string{"test macos terminal esc-f submit"}
	chat.PromptRow = 0
	chat.PromptCol = len("test macos terminal esc-f submit")
	chat.HandleKey([]byte("\x1bf"))
	if len(chat.Turns) < 3 || chat.Turns[len(chat.Turns)-1].Content != "test macos terminal esc-f submit" {
		t.Fatalf("expected turn submitted with macOS Option+RightArrow (ESC f), got turns: %+v", chat.Turns)
	}

	// 0d. CSI modifier 9 Meta+RightArrow (\x1b[1;9C) submits prompt
	chat.PromptLines = []string{"test meta+rightarrow submit"}
	chat.PromptRow = 0
	chat.PromptCol = len("test meta+rightarrow submit")
	chat.HandleKey([]byte("\x1b[1;9C"))
	if len(chat.Turns) < 4 || chat.Turns[len(chat.Turns)-1].Content != "test meta+rightarrow submit" {
		t.Fatalf("expected turn submitted with Meta+RightArrow (CSI 1;9C), got turns: %+v", chat.Turns)
	}

	// 1. Ctrl+S (ASCII 19) submits prompt
	chat.PromptLines = []string{"test ctrl+s submit"}
	chat.PromptRow = 0
	chat.PromptCol = len("test ctrl+s submit")
	chat.HandleKey([]byte{19})
	if len(chat.Turns) < 3 || chat.Turns[len(chat.Turns)-1].Content != "test ctrl+s submit" {
		t.Fatalf("expected turn submitted with Ctrl+S, got turns: %+v", chat.Turns)
	}

	// 2. Alt+Enter (\x1b\r) submits prompt
	chat.PromptLines = []string{"test alt+enter submit"}
	chat.PromptRow = 0
	chat.PromptCol = len("test alt+enter submit")
	chat.HandleKey([]byte("\x1b\r"))
	if len(chat.Turns) < 4 || chat.Turns[len(chat.Turns)-1].Content != "test alt+enter submit" {
		t.Fatalf("expected turn submitted with Alt+Enter, got turns: %+v", chat.Turns)
	}

	// 3. Kitty Ctrl+S (\x1b[115;5u) submits prompt
	chat.PromptLines = []string{"test kitty ctrl+s submit"}
	chat.PromptRow = 0
	chat.PromptCol = len("test kitty ctrl+s submit")
	chat.HandleKey([]byte("\x1b[115;5u"))
	if len(chat.Turns) < 5 || chat.Turns[len(chat.Turns)-1].Content != "test kitty ctrl+s submit" {
		t.Fatalf("expected turn submitted with Kitty Ctrl+S, got turns: %+v", chat.Turns)
	}

	// 4. Ctrl+D (byte 4) is STRICTLY IGNORED: must NOT submit and must NOT insert character
	initialTurns := len(chat.Turns)
	chat.PromptLines = []string{"prompt before ctrl+d"}
	chat.PromptRow = 0
	chat.PromptCol = len("prompt before ctrl+d")
	chat.HandleKey([]byte{4})
	if len(chat.Turns) != initialTurns {
		t.Fatalf("STRICT RULE BROKEN: Ctrl+D must NOT submit prompt")
	}
	if chat.PromptLines[0] != "prompt before ctrl+d" {
		t.Fatalf("STRICT RULE BROKEN: Ctrl+D must not modify prompt, got: %q", chat.PromptLines[0])
	}

	// 5. Ctrl+Z (byte 26) is STRICTLY IGNORED: must NOT submit and must NOT insert character
	chat.HandleKey([]byte{26})
	if len(chat.Turns) != initialTurns {
		t.Fatalf("STRICT RULE BROKEN: Ctrl+Z must NOT submit prompt")
	}
	if chat.PromptLines[0] != "prompt before ctrl+d" {
		t.Fatalf("STRICT RULE BROKEN: Ctrl+Z must not modify prompt, got: %q", chat.PromptLines[0])
	}
}

func TestChatUIAutocompleteFlow(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 80, 24)
	chat.Auto.AllFiles = []string{"cmd/ask/main.go", "internal/cli/editor.go", "internal/cli/files.go", "README.md"}

	// 1. Typing '@' triggers autocomplete
	chat.HandleKey([]byte("@"))
	if !chat.Auto.Active {
		t.Fatalf("expected autocomplete to be active after '@'")
	}

	// 2. Typing 'fil' filters candidates
	chat.HandleKey([]byte("f"))
	chat.HandleKey([]byte("i"))
	chat.HandleKey([]byte("l"))
	if len(chat.Auto.Candidates) != 1 || chat.Auto.Candidates[0] != "internal/cli/files.go" {
		t.Fatalf("expected candidates to match 'internal/cli/files.go', got: %v", chat.Auto.Candidates)
	}

	// 3. Tab selects candidate and appends trailing space
	chat.HandleKey([]byte{9}) // Tab
	if chat.Auto.Active {
		t.Fatalf("expected autocomplete to be dismissed after Tab")
	}
	expected := "@internal/cli/files.go "
	if chat.PromptLines[0] != expected {
		t.Fatalf("expected prompt to be %q, got %q", expected, chat.PromptLines[0])
	}

	// 4. Pasting text with '@' does NOT trigger autocomplete
	pasteWithAt := []byte("check @README.md here")
	chat.HandleKey(pasteWithAt)
	if chat.Auto.Active {
		t.Fatalf("pasted multi-character string must NOT trigger autocomplete")
	}
}

func TestChatUIWordNavigation(t *testing.T) {
	cfg := &Config{Model: "gpt-4"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 80, 24)
	chat.PromptLines = []string{"alpha beta gamma"}
	chat.PromptRow = 0
	chat.PromptCol = 0

	// 1. Ctrl+Right jumps across "alpha " to end of "beta" or start of next word
	chat.HandleKey([]byte("\x1b[1;5C"))
	if chat.PromptCol != 5 { // end of "alpha"
		t.Fatalf("expected PromptCol=5 after first word jump right, got %d", chat.PromptCol)
	}

	chat.HandleKey([]byte("\x1b[1;5C"))
	if chat.PromptCol != 10 { // end of "beta"
		t.Fatalf("expected PromptCol=10 after second word jump right, got %d", chat.PromptCol)
	}

	// 2. Ctrl+Left jumps backward to start of "beta"
	chat.HandleKey([]byte("\x1b[1;5D"))
	if chat.PromptCol != 6 { // start of "beta"
		t.Fatalf("expected PromptCol=6 after word jump left, got %d", chat.PromptCol)
	}

	chat.HandleKey([]byte("\x1b[1;5D"))
	if chat.PromptCol != 0 { // start of "alpha"
		t.Fatalf("expected PromptCol=0 after second word jump left, got %d", chat.PromptCol)
	}
}

func TestClipboardConfirmationIndicator(t *testing.T) {
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 60, 15)
	chat.Turns = append(chat.Turns, ChatTurn{Role: "assistant", Content: "line to copy"})
	chat.rebuildReversedLines()

	chat.ActiveRegion = RegionHistory
	chat.Selecting = true
	chat.SelStartR = 1
	chat.SelStartC = 0
	chat.SelEndR = 1
	chat.SelEndC = 11

	// Press 'y' to copy
	chat.HandleKey([]byte("y"))

	dividerRow := chat.PromptVisibleLines()
	rendered := chat.RenderRow(dividerRow)
	if !strings.Contains(rendered, "[Copied to clipboard]") {
		t.Fatalf("expected divider row to display '[Copied to clipboard]', got: %q", rendered)
	}
}

func TestSlashCommandInteractiveDropdownAndDispatch(t *testing.T) {
	t.Setenv("ASK_CONFIG_DIR", t.TempDir())
	cfg := &Config{Model: "gpt-4", APIKey: "test-key"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 60, 15)

	// 1. Typing '/' at line start activates slash dropdown
	chat.HandleKey([]byte("/"))
	if !chat.Auto.Active || chat.Auto.Mode != AutocompleteModeSlash {
		t.Fatalf("expected slash autocomplete active, got: active=%v mode=%v", chat.Auto.Active, chat.Auto.Mode)
	}

	// 2. Typing 'h' filters to /help
	chat.HandleKey([]byte("h"))
	if len(chat.Auto.Candidates) != 1 || chat.Auto.Candidates[0] != "/help" {
		t.Fatalf("expected candidate '/help', got %v", chat.Auto.Candidates)
	}

	// 3. Pressing Enter dispatches the slash command immediately
	chat.HandleKey([]byte{13})
	if chat.Auto.Active {
		t.Fatal("expected autocomplete to be dismissed after Enter")
	}
	if len(chat.Turns) < 2 {
		t.Fatalf("expected user and assistant turns after /help dispatch, got %d turns", len(chat.Turns))
	}
	if !strings.Contains(chat.Turns[len(chat.Turns)-1].Content, "ask chat commands:") {
		t.Fatalf("expected /help response, got: %q", chat.Turns[len(chat.Turns)-1].Content)
	}
}

func TestOnionPeelingDirectoryTraversalInChatUI(t *testing.T) {
	tempDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tempDir, "src", "core"), 0755)
	_ = os.WriteFile(filepath.Join(tempDir, "root.go"), []byte("package root"), 0644)
	_ = os.WriteFile(filepath.Join(tempDir, "src", "app.go"), []byte("package app"), 0644)

	cfg := &Config{Model: "gpt-4"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 80, 24)
	chat.Auto.Cwd = tempDir

	// 1. Type '@' -> lists root entries [root.go, src/]
	chat.HandleKey([]byte("@"))
	if !chat.Auto.Active {
		t.Fatal("expected active autocomplete")
	}

	// 2. Filter to 'src/'
	chat.HandleKey([]byte("s"))
	chat.HandleKey([]byte("r"))
	chat.HandleKey([]byte("c"))
	if chat.Auto.SelectedCandidate() != "src/" {
		t.Fatalf("expected selected candidate 'src/', got %q", chat.Auto.SelectedCandidate())
	}

	// 3. Tab on directory: peels onion! Inserts @src/, stays active, lists src/ entries
	chat.HandleKey([]byte{9}) // Tab
	if !chat.Auto.Active {
		t.Fatal("expected autocomplete to remain active when directory is selected (onion-peeling)")
	}
	if chat.PromptLines[0] != "@src/" {
		t.Fatalf("expected prompt to be '@src/', got %q", chat.PromptLines[0])
	}
	if len(chat.Auto.Candidates) != 2 || chat.Auto.Candidates[0] != "src/app.go" || chat.Auto.Candidates[1] != "src/core/" {
		t.Fatalf("expected entries inside src/ [src/app.go src/core/], got %v", chat.Auto.Candidates)
	}

	// 4. Select file 'src/app.go' with Tab: completes with trailing space and closes
	chat.HandleKey([]byte{9}) // Tab
	if chat.Auto.Active {
		t.Fatal("expected autocomplete to close when file is selected")
	}
	expected := "@src/app.go "
	if chat.PromptLines[0] != expected {
		t.Fatalf("expected prompt %q, got %q", expected, chat.PromptLines[0])
	}
}

func TestChatUIExitConfirmation(t *testing.T) {
	cfg := &Config{Model: "gpt-4"}
	chat := NewChatUI(cfg, nil, QueryOptions{}, "", 80, 24)

	// 1. Submitting /exit activates confirmation mode (does not exit immediately)
	chat.PromptLines = []string{"/exit"}
	shouldExit := chat.submitPrompt()
	if shouldExit {
		t.Fatal("expected /exit to NOT exit immediately, but require confirmation")
	}
	if chat.ConfirmState != ConfirmExit || chat.ConfirmChoice != 0 {
		t.Fatalf("expected ConfirmExit with choice 0 (Yes), got state=%v choice=%d", chat.ConfirmState, chat.ConfirmChoice)
	}

	// 2. Pressing Esc cancels confirmation
	chat.HandleKey([]byte{27})
	if chat.ConfirmState != ConfirmNone {
		t.Fatalf("expected ConfirmNone after Esc, got %v", chat.ConfirmState)
	}

	// 3. Submitting /exit again, toggling Right arrow selects No (choice 1)
	chat.PromptLines = []string{"/exit"}
	chat.submitPrompt()
	chat.HandleKey([]byte("\x1b[C")) // Right arrow
	if chat.ConfirmChoice != 1 {
		t.Fatalf("expected choice 1 (No) after Right arrow, got %d", chat.ConfirmChoice)
	}

	// 4. Pressing Enter on No cancels confirmation
	chat.HandleKey([]byte{13})
	if chat.ConfirmState != ConfirmNone {
		t.Fatalf("expected ConfirmNone after selecting No and pressing Enter, got %v", chat.ConfirmState)
	}

	// 5. Submitting /exit again, pressing Enter on Yes (choice 0) returns shouldExit = true
	chat.PromptLines = []string{"/exit"}
	chat.submitPrompt()
	if chat.ConfirmChoice != 0 {
		t.Fatalf("expected choice 0 (Yes), got %d", chat.ConfirmChoice)
	}
	exited := chat.HandleKey([]byte{13})
	if !exited {
		t.Fatal("expected HandleKey to return true when confirming Exit")
	}
}

func TestChatUIClearConfirmationAndToast(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("ASK_CONFIG_DIR", tempDir)
	cfg := &Config{Model: "gpt-4"}
	session := &Session{ID: "test-sess", Messages: []Message{{Role: "user", Content: "prior context"}}}
	chat := NewChatUI(cfg, session, QueryOptions{}, "", 80, 24)

	if len(chat.Turns) == 0 {
		t.Fatal("expected turns loaded from session")
	}

	// 1. Submitting /clear activates confirmation mode without wiping history
	chat.PromptLines = []string{"/clear"}
	chat.submitPrompt()
	if chat.ConfirmState != ConfirmClear {
		t.Fatalf("expected ConfirmClear, got %v", chat.ConfirmState)
	}
	if len(chat.Turns) == 0 {
		t.Fatal("turns must NOT be cleared prior to confirmation")
	}

	// 2. Pressing Esc cancels confirmation without clearing
	chat.HandleKey([]byte{27})
	if chat.ConfirmState != ConfirmNone {
		t.Fatalf("expected ConfirmNone after Esc, got %v", chat.ConfirmState)
	}
	if len(chat.Turns) == 0 {
		t.Fatal("turns must remain intact after cancel")
	}

	// 3. Submitting /clear and confirming with Enter clears history and fires toast
	chat.PromptLines = []string{"/clear"}
	chat.submitPrompt()
	chat.HandleKey([]byte{13}) // Enter on Yes
	if len(chat.Turns) != 0 {
		t.Fatalf("expected 0 turns after confirmed clear, got %d", len(chat.Turns))
	}
	if len(chat.Session.Messages) != 0 {
		t.Fatalf("expected 0 session messages after confirmed clear, got %d", len(chat.Session.Messages))
	}
	if chat.ToastMessage != "Chat history cleared" {
		t.Fatalf("expected toast 'Chat history cleared', got %q", chat.ToastMessage)
	}
}

func TestChatUIBtwTangentBehavior(t *testing.T) {
	cfg := &Config{Model: "gpt-4"}
	session := &Session{ID: "test-sess", Messages: []Message{}}
	chat := NewChatUI(cfg, session, QueryOptions{}, "", 80, 24)

	// 1. Blank /btw displays usage turn without calling API
	chat.PromptLines = []string{"/btw"}
	chat.submitPrompt()
	if len(chat.Turns) < 2 {
		t.Fatalf("expected 2 turns (user + assistant usage hint), got %d", len(chat.Turns))
	}
	lastTurn := chat.Turns[len(chat.Turns)-1]
	if !lastTurn.IsBTW {
		t.Fatal("expected IsBTW to be true on usage turn")
	}
	if !strings.Contains(lastTurn.Content, "Usage: /btw <question>") {
		t.Fatalf("expected usage hint in content, got %q", lastTurn.Content)
	}

	// 2. /btw with question marks user turn with IsBTW: true
	chat.PromptLines = []string{"/btw how do I format date in bash?"}
	chat.submitPrompt()
	userTurn := chat.Turns[len(chat.Turns)-1]
	if !userTurn.IsBTW {
		t.Fatal("expected IsBTW: true on user tangent turn")
	}
	if userTurn.Content != "how do I format date in bash?" {
		t.Fatalf("expected prefix stripped, got %q", userTurn.Content)
	}
}
