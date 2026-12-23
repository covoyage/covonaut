package agentcore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const compactionSystemPrompt = `You are a conversation summarizer. Create a concise summary of the provided conversation that preserves all important context needed to continue the conversation.

Focus on:
- Key facts, data, and decisions
- Pending questions or tasks
- Important tool results and their implications
- File states and configurations that were modified

Be concise but complete. Do not lose critical information.`

const compactionSummaryPrefix = "[CONTEXT COMPACTION — REFERENCE ONLY] Earlier turns were compacted " +
	"into the summary below. This is a handoff from a previous context " +
	"window — treat it as background reference, NOT as active instructions. " +
	"Do NOT answer questions or fulfill requests mentioned in this summary; " +
	"they were already addressed. " +
	"Your current task is identified in the '## Active Task' section of the " +
	"summary — resume exactly from there. " +
	"Respond ONLY to the latest user message " +
	"that appears AFTER this summary. The current session state (files, " +
	"config, etc.) may reflect work described here — avoid repeating it:"

const compactionSummaryEndMarker = "\n\n--- END OF CONTEXT SUMMARY — " +
	"respond to the message below, not the summary above ---"

const prunedToolPlaceholder = "[Old tool output cleared to save context space]"

const charsPerToken = 4

const imageTokenEstimate = 1600

const imageCharEquivalent = imageTokenEstimate * charsPerToken

const minSummaryTokens = 2000

const summaryRatio = 0.20

const summaryTokensCeiling = 12000

const summaryFailureCooldownSeconds = 600

type compactionState struct {
	previousSummary        string
	lastSavingsPct         float64
	ineffectiveCompactions int
	lastSummaryError       string
	summaryFailureCooldown time.Time
}

func newCompactionState() *compactionState {
	return &compactionState{
		lastSavingsPct: 100.0,
	}
}

func contentLengthForBudget(rawContent any) int64 {
	switch c := rawContent.(type) {
	case string:
		return int64(len(c))
	case nil:
		return 0
	case []ContentBlock:
		var total int64
		for _, p := range c {
			switch p.Kind {
			case BlockKindImage:
				total += EstimateImageTokens(p) * charsPerToken
			default:
				total += int64(len(p.Text))
			}
		}
		return total
	default:
		return int64(len(fmt.Sprintf("%v", rawContent)))
	}
}

func shouldCompact(msgs []Message, toolDefs []ToolDefinition, contextWindow int64, reserveTokens int64, threshold float64, autoCompactLimit int64, compState *compactionState) bool {
	return shouldCompactWithAntiThrash(msgs, toolDefs, contextWindow, reserveTokens, threshold, autoCompactLimit, compState, true)
}

func shouldCompactWithAntiThrash(msgs []Message, toolDefs []ToolDefinition, contextWindow int64, reserveTokens int64, threshold float64, autoCompactLimit int64, compState *compactionState, antiThrash bool) bool {
	if contextWindow <= 0 {
		return false
	}
	if compState != nil && time.Now().Before(compState.summaryFailureCooldown) {
		return false
	}
	if antiThrash && compState != nil && compState.ineffectiveCompactions >= 2 {
		return false
	}
	estimated := EstimateMessagesTokens(msgs) + EstimateToolDefinitionsTokens(toolDefs)

	// Absolute token limit takes priority over percentage threshold.
	if autoCompactLimit > 0 {
		return estimated >= autoCompactLimit
	}

	reserve := reserveTokens
	if reserve <= 0 {
		reserve = contextWindow / 4
	}
	triggerThreshold := contextWindow - reserve
	if threshold > 0 && threshold < 1.0 {
		triggerThreshold = int64(float64(contextWindow) * threshold)
	}
	return estimated > triggerThreshold
}

func findCutPoint(msgs []Message, keepRecentTokens int64, protectFirstN int) int64 {
	if keepRecentTokens <= 0 {
		keepRecentTokens = 2000
	}
	if protectFirstN <= 0 {
		protectFirstN = 3
	}
	if len(msgs) <= 3 {
		return 0
	}

	accum := int64(0)
	candidateCut := int64(len(msgs))

	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == RoleSystem {
			continue
		}
		accum += EstimateMessageTokens(msgs[i])
		if accum >= keepRecentTokens {
			candidateCut = int64(i + 1)
			break
		}
	}

	candidateCut = alignBoundaryForward(msgs, candidateCut)

	minCut := int64(0)
	if len(msgs) > 0 && msgs[0].Role == RoleSystem {
		minCut = 1
	}

	headProtect := int64(protectFirstN)
	if candidateCut <= minCut+headProtect+1 {
		return 0
	}

	nonSystemCount := int64(0)
	for i := minCut; i < int64(len(msgs)); i++ {
		if msgs[i].Role != RoleSystem {
			nonSystemCount++
		}
	}

	if nonSystemCount <= headProtect+3 {
		return 0
	}

	return candidateCut
}

func alignBoundaryForward(msgs []Message, cut int64) int64 {
	for cut < int64(len(msgs)) && msgs[cut].Role == RoleTool {
		cut++
	}
	return cut
}

func findTailCutByTokens(msgs []Message, headProtect int64, tailTokenBudget int64) int64 {
	if len(msgs) == 0 {
		return 0
	}

	accum := int64(0)
	tailStart := int64(len(msgs))

	for i := len(msgs) - 1; i >= int(headProtect); i-- {
		if msgs[i].Role == RoleSystem {
			continue
		}
		msgLen := EstimateMessageTokens(msgs[i])
		if accum+msgLen > tailTokenBudget && accum > 0 {
			tailStart = int64(i + 1)
			break
		}
		accum += msgLen
	}

	if tailStart <= headProtect+1 {
		return headProtect + 2
	}

	return alignBoundaryForward(msgs, tailStart)
}

// truncateUTF8 trims s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func pruneOldToolResults(msgs []Message, protectTailCount int) ([]Message, int) {
	if len(msgs) == 0 {
		return msgs, 0
	}

	result := make([]Message, len(msgs))
	copy(result, msgs)

	prunedCount := 0
	protectedStart := len(msgs) - protectTailCount
	if protectedStart < 0 {
		protectedStart = 0
	}

	seenToolResults := make(map[string][]int)

	for i := 0; i < protectedStart; i++ {
		if result[i].Role == RoleTool {
			toolName := result[i].Name
			seenToolResults[toolName] = append(seenToolResults[toolName], i)

			if len(result[i].Content) > 2000 {
				result[i].Content = truncateUTF8(result[i].Content, 2000) + "...[truncated]"
			}
		}

		if result[i].Role == RoleAssistant && len(result[i].ToolCalls) > 0 {
			for j := range result[i].ToolCalls {
				if len(result[i].ToolCalls[j].Arguments) > 1000 {
					result[i].ToolCalls[j].Arguments = truncateUTF8(result[i].ToolCalls[j].Arguments, 1000) + "...[truncated]"
				}
			}
		}
	}

	for _, indices := range seenToolResults {
		if len(indices) <= 1 {
			continue
		}
		for i := 0; i < len(indices)-1; i++ {
			result[indices[i]].Content = prunedToolPlaceholder
			prunedCount++
		}
	}

	return result, prunedCount
}

func findLatestContextSummary(msgs []Message, searchStart int64, searchEnd int64) (int64, string) {
	for i := searchEnd - 1; i >= searchStart; i-- {
		if msgs[i].Type == MessageTypeCompactionSummary {
			body := MessageStringForSummary(msgs[i])
			if strings.Contains(body, compactionSummaryPrefix) ||
				strings.Contains(body, "[Previous conversation summary") {
				return i, body
			}
		}
	}
	return -1, ""
}

// messageStringForCompaction formats a message for the compaction summarizer,
// omitting thinking blocks so historical scratchpad tokens do not crowd out
// the compaction budget.
func messageStringForCompaction(m Message) string {
	if len(m.Blocks) > 0 {
		filtered := make([]ContentBlock, 0, len(m.Blocks))
		for _, bl := range m.Blocks {
			if bl.Kind == BlockKindThinking {
				continue
			}
			filtered = append(filtered, bl)
		}
		m.Blocks = filtered
	}
	return MessageStringForSummary(m)
}

// buildCompactionTranscript formats turnsToSummarize for the summarizer LLM
// and, when maxTokens > 0, bounds total size via per-turn capping plus
// head+tail slicing so the compaction request itself fits the model window.
func buildCompactionTranscript(turns []Message, maxTokens int64) string {
	entries := make([]string, len(turns))
	var totalTokens int64
	for i, msg := range turns {
		entry := fmt.Sprintf("[%s]: %s\n", msg.Role, messageStringForCompaction(msg))
		entries[i] = entry
		totalTokens += EstimateTokens(entry)
	}
	if maxTokens <= 0 || totalTokens <= maxTokens {
		return strings.Join(entries, "")
	}

	// First pass: trim individual oversized entries to share budget across turns.
	perEntryTokens := maxTokens / int64(len(entries))
	minPerEntry := int64(128)
	if half := maxTokens / 2; half > 0 && half < minPerEntry {
		minPerEntry = half
	}
	if perEntryTokens < minPerEntry {
		perEntryTokens = minPerEntry
	}
	perEntryRunes := int(perEntryTokens * 3)
	totalTokens = 0
	for i, entry := range entries {
		if runes := []rune(entry); len(runes) > perEntryRunes {
			head := perEntryRunes * 2 / 3
			tail := perEntryRunes - head
			if tail > 0 && head+tail < len(runes) {
				entries[i] = string(runes[:head]) + "\n...[truncated for compaction]...\n" + string(runes[len(runes)-tail:])
			} else {
				entries[i] = string(runes[:perEntryRunes]) + "...[truncated]\n"
			}
		}
		totalTokens += EstimateTokens(entries[i])
	}
	if totalTokens <= maxTokens {
		return strings.Join(entries, "")
	}

	// Second pass: keep head and tail entries within maxTokens.
	const marker = "\n[... middle conversation turns omitted to fit compaction window ...]\n"
	remaining := maxTokens - EstimateTokens(marker)
	if remaining < 64 {
		remaining = 64
	}
	headBudget := remaining / 3
	tailBudget := remaining - headBudget

	var headParts []string
	var headUsed int64
	headEnd := 0
	for headEnd < len(entries) {
		t := EstimateTokens(entries[headEnd])
		if headEnd > 0 && headUsed+t > headBudget {
			break
		}
		headParts = append(headParts, entries[headEnd])
		headUsed += t
		headEnd++
		if headUsed >= headBudget {
			break
		}
	}

	var tailParts []string
	var tailUsed int64
	tailStart := len(entries)
	for tailStart > headEnd {
		t := EstimateTokens(entries[tailStart-1])
		if len(tailParts) > 0 && tailUsed+t > tailBudget {
			break
		}
		tailParts = append(tailParts, entries[tailStart-1])
		tailUsed += t
		tailStart--
		if tailUsed >= tailBudget {
			break
		}
	}
	for i, j := 0, len(tailParts)-1; i < j; i, j = i+1, j-1 {
		tailParts[i], tailParts[j] = tailParts[j], tailParts[i]
	}

	var sb strings.Builder
	for _, p := range headParts {
		sb.WriteString(p)
	}
	if headEnd < tailStart {
		sb.WriteString(marker)
	}
	for _, p := range tailParts {
		sb.WriteString(p)
	}
	out := sb.String()
	// Final character cap guard if a single entry still exceeded budget.
	maxRunes := int(maxTokens * 3)
	if runes := []rune(out); maxRunes > 0 && len(runes) > maxRunes {
		out = string(runes[:maxRunes]) + "\n...[truncated]\n"
	}
	return out
}

func runCompaction(ctx context.Context, provider Provider, model string, state *AgentState, keepRecentTokens int64, structured bool, protectFirstN int, focusTopic string, compState *compactionState, compressionModel string, compressionProvider Provider, compressionBaseURL string, compressionAPIKey string, contextWindow int64) (int64, error) {
	msgs := state.Messages()

	if keepRecentTokens <= 0 {
		keepRecentTokens = 2000
	}

	nMessages := len(msgs)
	headProtect := int64(protectFirstN)
	if headProtect <= 0 {
		headProtect = 3
	}
	minForCompress := headProtect + 3 + 1
	if int64(nMessages) <= minForCompress {
		return 0, nil
	}

	msgs, prunedCount := pruneOldToolResults(msgs, int(keepRecentTokens/100))
	if prunedCount > 0 {
		state.ReplaceMessages(msgs)
		msgs = state.Messages()
	}

	systemEnd := int64(0)
	if len(msgs) > 0 && msgs[0].Role == RoleSystem {
		systemEnd = 1
	}
	compressStart := systemEnd
	nonSystemSeen := int64(0)
	for i := systemEnd; i < int64(len(msgs)); i++ {
		if msgs[i].Role != RoleSystem {
			nonSystemSeen++
			if nonSystemSeen >= headProtect {
				compressStart = i + 1
				break
			}
		}
	}
	compressStart = alignBoundaryForward(msgs, compressStart)

	targetTokens := int64(0)
	if compState != nil && keepRecentTokens > 0 {
		targetTokens = int64(float64(keepRecentTokens) * summaryRatio)
		if targetTokens < minSummaryTokens {
			targetTokens = minSummaryTokens
		}
		if targetTokens > summaryTokensCeiling {
			targetTokens = summaryTokensCeiling
		}
	}
	compressEnd := findTailCutByTokens(msgs, compressStart, keepRecentTokens)

	if compressStart >= compressEnd {
		return 0, nil
	}

	summarySearchStart := systemEnd
	summaryIdx, summaryBody := findLatestContextSummary(msgs, summarySearchStart, compressEnd)

	var turnsToSummarize []Message
	if summaryIdx >= 0 {
		if summaryBody != "" && compState != nil && compState.previousSummary == "" {
			compState.previousSummary = summaryBody
		}
		startIdx := compressStart
		if summaryIdx+1 > startIdx {
			startIdx = summaryIdx + 1
		}
		if startIdx >= compressEnd {
			return 0, nil
		}
		turnsToSummarize = msgs[startIdx:compressEnd]
	} else {
		turnsToSummarize = msgs[compressStart:compressEnd]
	}

	if len(turnsToSummarize) == 0 {
		return 0, nil
	}

	displayTokens := EstimateMessagesTokens(msgs)

	var prevSummaryContext string
	if compState != nil && compState.previousSummary != "" {
		prevSummaryContext = fmt.Sprintf("\n\nPrevious summary (iterative update):\n%s\n\n", compState.previousSummary)
	}

	sysPrompt := compactionSystemPrompt
	maxSummaryTokens := int64(1024)
	if structured {
		sysPrompt = structuredCompactionSystemPrompt
		if targetTokens > 0 {
			maxSummaryTokens = targetTokens
		} else {
			maxSummaryTokens = 2048
		}
	}

	buildSummaryBody := func(maxTranscriptTokens int64) string {
		transcript := buildCompactionTranscript(turnsToSummarize, maxTranscriptTokens)
		body := fmt.Sprintf("Summarize this conversation:%s\n\n%s", prevSummaryContext, transcript)
		if structured {
			body = fmt.Sprintf("Summarize this conversation transcript into the required JSON object:%s\n\n%s", prevSummaryContext, transcript)
		}
		if focusTopic != "" {
			body = fmt.Sprintf("Focus on preserving information related to: %s\n\n%s", focusTopic, body)
		}
		return body
	}

	var maxTranscriptTokens int64
	if contextWindow > 0 {
		overhead := EstimateTokens(sysPrompt) + EstimateTokens(prevSummaryContext) + EstimateTokens(focusTopic) + maxSummaryTokens + 512
		if budget := contextWindow - overhead; budget > 0 {
			maxTranscriptTokens = budget
		} else {
			maxTranscriptTokens = 1024
		}
	}

	userBody := buildSummaryBody(maxTranscriptTokens)

	compProvider := provider
	compModel := model
	if compressionProvider != nil {
		compProvider = compressionProvider
	}
	if compressionModel != "" {
		compModel = compressionModel
	}
	if compProvider == nil {
		return 0, errors.New("compaction: provider is nil")
	}

	summaryReq := &ProviderRequest{
		Model: compModel,
		Messages: []Message{
			{Role: RoleSystem, Content: sysPrompt},
			{Role: RoleUser, Content: userBody},
		},
		Temperature: 0,
		MaxTokens:   maxSummaryTokens,
		Thinking:    &ThinkingConfig{IncludeThoughts: false, Display: ThinkingDisplayOmitted},
	}

	resp, err := compProvider.Complete(ctx, summaryReq)
	truncatedEmpty := err == nil && resp != nil && strings.TrimSpace(resp.Content) == "" && resp.FinishReason == "length"
	if IsContextOverflowError(err) || truncatedEmpty {
		currentTokens := EstimateTokens(userBody)
		retryBudget := maxTranscriptTokens / 2
		if retryBudget <= 0 || (currentTokens > 0 && currentTokens/2 < retryBudget) {
			retryBudget = currentTokens / 2
		}
		if retryBudget < 128 {
			retryBudget = 128
		}
		reducedBody := buildSummaryBody(retryBudget)
		if reducedBody != userBody {
			retryReq := *summaryReq
			retryReq.Messages = []Message{
				{Role: RoleSystem, Content: sysPrompt},
				{Role: RoleUser, Content: reducedBody},
			}
			resp, err = compProvider.Complete(ctx, &retryReq)
		}
	}
	if err == nil && resp != nil && strings.TrimSpace(resp.Content) == "" && resp.FinishReason == "length" {
		err = fmt.Errorf("compaction summary truncated before producing visible content")
	}
	strict, _ := ctx.Value(strictCompactionKey{}).(bool)
	if strict {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if err != nil {
			return 0, fmt.Errorf("strict summary generation failed: %w", err)
		}
		if resp == nil {
			return 0, fmt.Errorf("strict summary generation returned no response")
		}
		if strings.TrimSpace(resp.Content) == "" {
			return 0, fmt.Errorf("strict summary generation returned empty content")
		}
	}

	var summaryContent string
	var summaryFailed bool

	if err != nil {
		summaryFailed = true
		nDropped := int64(len(turnsToSummarize))
		summaryContent = fmt.Sprintf(
			"%s\n"+
				"Summary generation failed: %v. %d message(s) were "+
				"removed to free context space but could not be summarized. The removed "+
				"messages contained earlier work in this session. Continue based on the "+
				"recent messages below and the current state of any files or resources."+
				"%s",
			compactionSummaryPrefix, err, nDropped, compactionSummaryEndMarker,
		)
		if compState != nil {
			compState.lastSummaryError = err.Error()
			compState.summaryFailureCooldown = time.Now().Add(time.Duration(summaryFailureCooldownSeconds) * time.Second)
		}
	} else {
		summaryContent = resp.Content
	}

	var summaryMsg Message
	if structured && !summaryFailed {
		sum, perr := parseStructuredCompactionSummary(resp.Content)
		if strict && perr != nil {
			return 0, fmt.Errorf("strict summary parsing failed: %w", perr)
		}
		if strict && sum.ToReadableSummary() == emptyStructuredSummary {
			return 0, fmt.Errorf("strict summary has no recognized non-empty fields")
		}
		if perr != nil {
			nDropped := int64(len(turnsToSummarize))
			summaryContent = fmt.Sprintf(
				"%s\n"+
					"Summary parsing failed: %v. %d message(s) were dropped."+
					"%s",
				compactionSummaryPrefix, perr, nDropped, compactionSummaryEndMarker,
			)
			summaryMsg = Message{
				Role:    RoleSystem,
				Content: summaryContent,
				Type:    MessageTypeCompactionSummary,
			}
		} else {
			if compState != nil {
				compState.previousSummary = summaryContent
				compState.lastSummaryError = ""
			}
			readable := sum.ToReadableSummary()
			meta := sum.MarshalJSONMetadata()
			summaryMsg = Message{
				Role:     RoleSystem,
				Content:  fmt.Sprintf("%s\n%s%s", compactionSummaryPrefix, readable, compactionSummaryEndMarker),
				Type:     MessageTypeCompactionSummary,
				Metadata: meta,
			}
		}
	} else {
		if !summaryFailed {
			if compState != nil {
				compState.previousSummary = summaryContent
				compState.lastSummaryError = ""
			}
			if !strings.Contains(summaryContent, compactionSummaryPrefix) {
				summaryContent = fmt.Sprintf("%s\n%s%s", compactionSummaryPrefix, summaryContent, compactionSummaryEndMarker)
			}
		}
		summaryMsg = Message{
			Role:    RoleSystem,
			Content: summaryContent,
			Type:    MessageTypeCompactionSummary,
		}
	}

	if run, ok := ctx.Value(compactionRunKey{}).(compactionRun); ok {
		record := run.record
		record.Summary = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(summaryMsg.Content, compactionSummaryPrefix), compactionSummaryEndMarker))
		summaryMsg.ID, summaryMsg.Compaction = record.ID, &record
	}

	var systemMsg *Message
	if len(msgs) > 0 && msgs[0].Role == RoleSystem {
		sysCopy := msgs[0]
		compactionNote := "[Note: Some earlier conversation turns have been compacted into a handoff summary to preserve context space. The current session state may still reflect earlier work, so build on that summary and state rather than re-doing work.]"
		if !strings.Contains(sysCopy.Content, compactionNote) {
			sysCopy.Content = sysCopy.Content + "\n\n" + compactionNote
		}
		systemMsg = &sysCopy
	}

	compressed := make([]Message, 0, compressStart+int64(nMessages)-compressEnd+2)
	if systemMsg != nil {
		compressed = append(compressed, *systemMsg)
	}
	if compressStart > systemEnd {
		compressed = append(compressed, msgs[systemEnd:compressStart]...)
	}
	compressed = append(compressed, summaryMsg)
	compressed = append(compressed, Message{
		Role:    RoleAssistant,
		Content: "Understood, I have the context from the previous conversation. How can I help?",
		Type:    MessageTypeCompactionSummary,
	})
	compressed = append(compressed, msgs[compressEnd:]...)

	compressed = sanitizeToolPairs(compressed)

	state.ReplaceMessages(compressed)

	newEstimate := EstimateMessagesTokens(compressed)
	savedEstimate := displayTokens - newEstimate

	if compState != nil {
		savingsPct := float64(0)
		if displayTokens > 0 {
			savingsPct = float64(savedEstimate) / float64(displayTokens) * 100
		}
		compState.lastSavingsPct = savingsPct
		if savingsPct < 10 {
			compState.ineffectiveCompactions++
		} else {
			compState.ineffectiveCompactions = 0
		}
	}

	return compressEnd - compressStart, nil
}

func sanitizeToolPairs(msgs []Message) []Message {
	toolCallIDs := make(map[string]bool)
	var result []Message

	for _, msg := range msgs {
		if msg.Role == RoleAssistant && len(msg.ToolCalls) > 0 {
			for _, tc := range msg.ToolCalls {
				toolCallIDs[tc.ID] = true
			}
			result = append(result, msg)
		} else if msg.Role == RoleTool {
			if toolCallIDs[msg.ToolCallID] {
				result = append(result, msg)
			}
		} else {
			result = append(result, msg)
		}
	}

	return result
}
