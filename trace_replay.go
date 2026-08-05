package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// TraceEvent 是一条已验证的 JSONL 审计事件。
type TraceEvent struct {
	Line      int
	Timestamp string
	Event     string
	Fields    Metadata
}

func (e TraceEvent) Correlation() map[string]string {
	result := make(map[string]string)
	for _, key := range []string{"session_id", "task_id", "turn_id", "batch_id", "tool_use_id"} {
		if value, ok := e.Fields[key].(string); ok {
			result[key] = value
		}
	}
	return result
}

// FailureTimelineItem 是失败或恢复事件的紧凑视图。
type FailureTimelineItem struct {
	Timestamp   string
	Event       string
	Correlation map[string]string
	Tool        string
	ErrorType   string
	Causes      []string
}

// TraceReplay 无副作用地重建 trace。
type TraceReplay struct{ Events []TraceEvent }

func LoadTraceReplay(path string) (*TraceReplay, error) {
	content, err := SafeRead(path)
	if err != nil {
		return nil, err
	}
	replay := &TraceReplay{}
	for index, line := range strings.Split(content, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(line))
		decoder.UseNumber()
		var fields Metadata
		if decoder.Decode(&fields) != nil {
			continue
		}
		var trailing any
		if err := decoder.Decode(&trailing); err != io.EOF {
			continue
		}
		event, eventOK := fields["event"].(string)
		timestamp, timestampOK := fields["timestamp"].(string)
		if !eventOK || !timestampOK {
			continue
		}
		replay.Events = append(replay.Events, TraceEvent{Line: index + 1, Timestamp: timestamp, Event: event, Fields: fields})
	}
	return replay, nil
}

func (r *TraceReplay) TaskEvents(taskID string) []TraceEvent {
	var result []TraceEvent
	for _, event := range r.Events {
		if event.Fields["task_id"] == taskID {
			result = append(result, event)
		}
	}
	return result
}

func (r *TraceReplay) Replay() map[string]map[string]map[string][]TraceEvent {
	result := make(map[string]map[string]map[string][]TraceEvent)
	for _, event := range r.Events {
		session, task, turn := traceScope(event.Fields, "session_id", "unknown"), traceScope(event.Fields, "task_id", "unscoped"), traceScope(event.Fields, "turn_id", "unscoped")
		if result[session] == nil {
			result[session] = make(map[string]map[string][]TraceEvent)
		}
		if result[session][task] == nil {
			result[session][task] = make(map[string][]TraceEvent)
		}
		result[session][task][turn] = append(result[session][task][turn], event)
	}
	return result
}

func (r *TraceReplay) FailureTimeline() []FailureTimelineItem {
	var result []FailureTimelineItem
	failureEvents := map[string]bool{"model_error": true, "session_error": true, "runtime_terminated": true, "retry": true, "approval_decision": true, "rollback_start": true, "rollback_completed": true, "rollback_failed": true, "rollback_discarded": true}
	for _, event := range r.Events {
		toolFailure := event.Event == "tool_end" && event.Fields["ok"] == false
		denied := event.Event == "approval_decision" && event.Fields["approved"] == false
		if !toolFailure && !denied && !failureEvents[event.Event] {
			continue
		}
		item := FailureTimelineItem{Timestamp: event.Timestamp, Event: event.Event, Correlation: event.Correlation()}
		item.Tool, _ = event.Fields["tool"].(string)
		item.ErrorType, _ = event.Fields["error_type"].(string)
		if causes, ok := event.Fields["caused_by_tool_ids"].([]any); ok {
			for _, cause := range causes {
				if text, ok := cause.(string); ok {
					item.Causes = append(item.Causes, text)
				}
			}
		}
		result = append(result, item)
	}
	return result
}

func FormatTraceReplay(replay *TraceReplay) string {
	if replay == nil || len(replay.Events) == 0 {
		return "Trace is empty."
	}
	lines := []string{fmt.Sprintf("Trace events: %d", len(replay.Events))}
	grouped := replay.Replay()
	for _, sessionID := range replayScopeOrder(replay.Events, "session_id", "unknown") {
		tasks := grouped[sessionID]
		lines = append(lines, fmt.Sprintf("session %s: %d task(s)", sessionID, len(tasks)))
		var sessionEvents []TraceEvent
		for _, event := range replay.Events {
			if traceScope(event.Fields, "session_id", "unknown") == sessionID {
				sessionEvents = append(sessionEvents, event)
			}
		}
		for _, taskID := range replayScopeOrder(sessionEvents, "task_id", "unscoped") {
			turns := tasks[taskID]
			lines = append(lines, fmt.Sprintf("  task %s: %d turn(s)", taskID, len(turns)))
		}
	}
	return strings.Join(lines, "\n")
}

func FormatFailureTimeline(replay *TraceReplay) string {
	items := replay.FailureTimeline()
	if len(items) == 0 {
		return "No failures recorded."
	}
	lines := make([]string, 0, len(items))
	for _, item := range items {
		detail := item.Event
		if item.Tool != "" {
			detail += " tool=" + item.Tool
		}
		if item.ErrorType != "" {
			detail += " error=" + item.ErrorType
		}
		if len(item.Causes) > 0 {
			detail += " caused_by=" + strings.Join(item.Causes, ",")
		}
		var correlation []string
		for _, key := range []string{"session_id", "task_id", "turn_id", "batch_id", "tool_use_id"} {
			if value := item.Correlation[key]; value != "" {
				correlation = append(correlation, key+"="+value)
			}
		}
		lines = append(lines, strings.TrimSpace(item.Timestamp+" "+detail+" "+strings.Join(correlation, " ")))
	}
	return strings.Join(lines, "\n")
}

func traceScope(fields Metadata, key, fallback string) string {
	if value, ok := fields[key].(string); ok {
		return value
	}
	return fallback
}

func replayScopeOrder(events []TraceEvent, key, fallback string) []string {
	seen := make(map[string]bool)
	result := make([]string, 0)
	for _, event := range events {
		value := traceScope(event.Fields, key, fallback)
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}
