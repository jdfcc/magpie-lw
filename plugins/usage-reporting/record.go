package usagereporting

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	entityConversation = "conversation"
	entityMessage      = "message"
	entityTurn         = "turn"
	entityModelRequest = "model_request"
	protocolChat       = "openai-chat"
	protocolResponses  = "openai-responses"
	maxSafeInteger     = int64(9007199254740991)
	maxRecordBytes     = 8192
)

type usageSnapshot struct {
	input, output, total *int64
	cacheRead, reasoning *int64
	status               string
	resolvedModel        string
}

type recordEnvelope struct {
	EntityType string         `json:"entityType"`
	EntityID   string         `json:"entityId"`
	Revision   int64          `json:"revision"`
	MetricAt   string         `json:"metricAt"`
	OccurredAt string         `json:"occurredAt"`
	Payload    map[string]any `json:"payload"`
	// TurnOrdinal is local display metadata only. It is never serialized
	// into snapshot_json, an outbox row or a WellCode batch.
	TurnOrdinal int64 `json:"-"`
}

type modelRequestContext struct {
	conversationID string
	turnID         string
	agentID        string
	purpose        string
}

func (c modelRequestContext) apply(payload map[string]any) {
	if c.conversationID != "" {
		payload["conversationId"] = c.conversationID
	}
	if c.turnID != "" {
		payload["turnId"] = c.turnID
	}
	if c.agentID != "" {
		payload["agentId"] = c.agentID
	}
	if c.purpose != "" {
		payload["purpose"] = c.purpose
	}
}

func timestamp(at time.Time) string {
	return at.UTC().Format("2006-01-02T15:04:05.000Z")
}

func runningPayload(connectionID, modelID, protocol string, startedAt time.Time, ctx modelRequestContext) map[string]any {
	payload := map[string]any{
		"connectionId": limitText(connectionID, 200),
		"modelId":      limitText(modelID, 200),
		"protocol":     protocol,
		"status":       "running",
		"startedAt":    timestamp(startedAt),
		"usageStatus":  "unknown",
	}
	ctx.apply(payload)
	return payload
}

func terminalPayload(base map[string]any, status string, at time.Time, snapshot usageSnapshot, haveUsage bool, resolvedModel string) map[string]any {
	payload := mergePayload(base, map[string]any{
		"status":           status,
		"finishedAt":       timestamp(at),
		"usageSource":      "upstream_proxy",
		"mappingVersion":   int64(1),
		"cacheWriteTokens": nil,
	})
	usageStatus := "unknown"
	if haveUsage {
		usageStatus = snapshot.status
	}
	var input, output, total, cacheRead, reasoning any
	if usageStatus != "unknown" {
		input, output, total = intValue(snapshot.input), intValue(snapshot.output), intValue(snapshot.total)
		cacheRead, reasoning = intValue(snapshot.cacheRead), intValue(snapshot.reasoning)
	}
	payload["inputTokens"] = input
	payload["outputTokens"] = output
	payload["totalTokens"] = total
	payload["cacheReadTokens"] = cacheRead
	payload["reasoningTokens"] = reasoning
	payload["usageStatus"] = usageStatus
	if model := strings.TrimSpace(resolvedModel); model != "" {
		payload["resolvedModel"] = limitText(model, 200)
	} else {
		delete(payload, "resolvedModel")
	}
	return payload
}

func interruptModelRequestPayload(base map[string]any, at time.Time) map[string]any {
	payload := mergePayload(base, map[string]any{
		"status":           "interrupted",
		"finishedAt":       timestamp(at),
		"cacheWriteTokens": nil,
		"usageSource":      "upstream_proxy",
		"mappingVersion":   int64(1),
	})
	for _, key := range []string{"inputTokens", "outputTokens", "totalTokens", "cacheReadTokens", "reasoningTokens"} {
		if _, ok := payload[key]; !ok {
			payload[key] = nil
		}
	}
	status, _ := payload["usageStatus"].(string)
	if status == "" {
		payload["usageStatus"] = "unknown"
		status = "unknown"
	}
	if status == "unknown" {
		for _, key := range []string{"inputTokens", "outputTokens", "totalTokens", "cacheReadTokens", "reasoningTokens"} {
			payload[key] = nil
		}
	}
	return payload
}

func conversationCreatedPayload(conversationID string, at time.Time) map[string]any {
	return map[string]any{
		"conversationId": conversationID,
		"origin":         "human",
		"status":         "created",
		"createdAt":      timestamp(at),
	}
}

func turnRunningPayload(conversationID, turnID, agentID string, at time.Time) map[string]any {
	return map[string]any{
		"conversationId": conversationID,
		"turnId":         turnID,
		"agentId":        agentID,
		"origin":         "human",
		"status":         "running",
		"startedAt":      timestamp(at),
	}
}

func messageUserPayload(conversationID, turnID string, at time.Time) map[string]any {
	return map[string]any{
		"conversationId": conversationID,
		"turnId":         turnID,
		"role":           "user",
		"origin":         "human",
		"status":         "completed",
		"finishedAt":     timestamp(at),
	}
}

func messageAssistantPayload(conversationID, turnID, status string, at time.Time) map[string]any {
	return map[string]any{
		"conversationId": conversationID,
		"turnId":         turnID,
		"role":           "assistant",
		"origin":         "system",
		"status":         status,
		"finishedAt":     timestamp(at),
	}
}

// turnEntityID derives the stable turn id WellCode would receive as a
// runtime runId. Magpie sees the user's turn ordinal in the conversation,
// not the agent's private run id, so the pair is hashed into a stable UUID.
// A real WellCode run id is a UUID; keeping the same shape avoids collector
// paths that treat turn ids as UUID columns even though the wire schema only
// says "1..200 characters".
func turnEntityID(conversationID string, turn int) string {
	if conversationID == "" || turn <= 0 {
		return ""
	}
	return uuid.NewSHA1(
		uuid.NameSpaceOID,
		[]byte("magpie-turn:"+conversationID+":"+strconv.Itoa(turn)),
	).String()
}

func messageUserEntityID(turnID string) string {
	if turnID == "" {
		return ""
	}
	return limitText(turnID+":user", 200)
}

func messageAssistantEntityID(turnID, modelRequestID string) string {
	if turnID == "" || modelRequestID == "" {
		return ""
	}
	return limitText(turnID+":answer:"+modelRequestID, 200)
}

func turnTerminalPayload(base map[string]any, status string, at time.Time) map[string]any {
	return mergePayload(base, map[string]any{
		"status":     status,
		"finishedAt": timestamp(at),
	})
}

func interruptTurnPayload(base map[string]any, at time.Time) map[string]any {
	return turnTerminalPayload(base, "interrupted", at)
}

func intValue(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func mergePayload(base, over map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(over))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		out[k] = v
	}
	return out
}

func canonicalPayload(payload map[string]any) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return "", err
	}
	sum := sha256.Sum256(bytes.TrimSpace(b.Bytes()))
	return hex.EncodeToString(sum[:]), nil
}

func decodeEnvelope(raw []byte) (recordEnvelope, error) {
	var env recordEnvelope
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return env, err
	}
	if env.Payload == nil {
		return env, errors.New("record has no payload")
	}
	return env, nil
}

func validateEnvelope(env recordEnvelope) error {
	switch env.EntityType {
	case entityConversation, entityMessage, entityTurn, entityModelRequest:
	default:
		return fmt.Errorf("entityType %q is unsupported", env.EntityType)
	}
	if env.EntityID == "" || textLen(env.EntityID) > 200 {
		return errors.New("entityId must be 1..200 characters")
	}
	if env.Revision < 1 || env.Revision > maxSafeInteger {
		return errors.New("revision is out of range")
	}
	if _, err := time.Parse(time.RFC3339Nano, env.MetricAt); err != nil {
		return errors.New("metricAt is not an ISO timestamp")
	}
	if _, err := time.Parse(time.RFC3339Nano, env.OccurredAt); err != nil {
		return errors.New("occurredAt is not an ISO timestamp")
	}
	return validatePayload(env.EntityType, env.Payload)
}

func validatePayload(entityType string, payload map[string]any) error {
	switch entityType {
	case entityConversation:
		return validateConversationPayload(payload)
	case entityMessage:
		return validateMessagePayload(payload)
	case entityTurn:
		return validateTurnPayload(payload)
	case entityModelRequest:
		return validateModelRequestPayload(payload)
	default:
		return fmt.Errorf("entityType %q is unsupported", entityType)
	}
}

func validateConversationPayload(payload map[string]any) error {
	if err := onlyFields(payload, "conversationId", "origin", "status", "createdAt", "title", "parentConversationId"); err != nil {
		return err
	}
	if err := textIDField(payload, "conversationId", true); err != nil {
		return err
	}
	if err := originField(payload); err != nil {
		return err
	}
	status, _ := payload["status"].(string)
	if status != "created" && status != "deleted" {
		return errors.New("conversation status is unsupported")
	}
	if err := timeField(payload, "createdAt", false); err != nil {
		return err
	}
	if title, ok := payload["title"]; ok {
		s, _ := title.(string)
		if s == "" || textLen(s) > 200 {
			return errors.New("title must be 1..200 characters")
		}
	}
	return nil
}

func validateMessagePayload(payload map[string]any) error {
	if err := onlyFields(
		payload,
		"conversationId", "turnId", "agentId", "role", "origin",
		"status", "startedAt", "finishedAt", "createdAt",
		"content", "contentTruncated",
	); err != nil {
		return err
	}
	if err := textIDField(payload, "conversationId", true); err != nil {
		return err
	}
	if err := textIDField(payload, "turnId", false); err != nil {
		return err
	}
	if err := textIDField(payload, "agentId", false); err != nil {
		return err
	}
	role, _ := payload["role"].(string)
	if role != "user" && role != "assistant" {
		return errors.New("message role is unsupported")
	}
	origin, ok := payload["origin"].(string)
	if !ok {
		return errors.New("origin is required")
	}
	switch origin {
	case "human", "system", "delegation", "history_copy":
	default:
		return errors.New("origin is unsupported")
	}
	status, _ := payload["status"].(string)
	switch status {
	case "created", "deleted", "accepted", "running", "completed",
		"failed", "cancelled", "interrupted", "partial":
	default:
		return errors.New("message status is unsupported")
	}
	for _, key := range []string{"startedAt", "finishedAt", "createdAt"} {
		if err := timeField(payload, key, false); err != nil {
			return err
		}
	}
	if content, ok := payload["content"]; ok {
		s, _ := content.(string)
		if textLen(s) > 4096 {
			return errors.New("content must be at most 4096 characters")
		}
	}
	if truncated, ok := payload["contentTruncated"]; ok {
		if _, ok := truncated.(bool); !ok {
			return errors.New("contentTruncated must be a boolean")
		}
	}
	return nil
}

func validateTurnPayload(payload map[string]any) error {
	if err := onlyFields(payload, "conversationId", "turnId", "agentId", "origin", "status", "startedAt", "finishedAt", "stats"); err != nil {
		return err
	}
	for _, key := range []string{"conversationId", "turnId", "agentId"} {
		if err := textIDField(payload, key, true); err != nil {
			return err
		}
	}
	if err := originField(payload); err != nil {
		return err
	}
	status, _ := payload["status"].(string)
	switch status {
	case "running":
		if err := timeField(payload, "startedAt", true); err != nil {
			return err
		}
		if _, ok := payload["finishedAt"]; ok {
			return errors.New("running turn has a finishedAt")
		}
	case "completed", "failed", "cancelled", "interrupted", "partial":
		if err := timeField(payload, "finishedAt", true); err != nil {
			return err
		}
	default:
		return errors.New("turn status is unsupported")
	}
	if stats, ok := payload["stats"]; ok {
		if _, ok := stats.(map[string]any); !ok {
			return errors.New("stats must be an object")
		}
	}
	return nil
}

func validateModelRequestPayload(payload map[string]any) error {
	allowed := map[string]bool{
		"connectionId": true, "modelId": true, "protocol": true, "status": true,
		"startedAt": true, "finishedAt": true, "resolvedModel": true,
		"inputTokens": true, "outputTokens": true, "totalTokens": true,
		"cacheReadTokens": true, "cacheWriteTokens": true, "reasoningTokens": true,
		"usageStatus": true, "usageSource": true, "mappingVersion": true,
		"conversationId": true, "turnId": true, "agentId": true, "purpose": true,
	}
	for key := range payload {
		if !allowed[key] {
			return fmt.Errorf("unexpected payload field %q", key)
		}
	}
	connectionID, ok := payload["connectionId"].(string)
	if !ok || connectionID == "" || textLen(connectionID) > 200 {
		return errors.New("connectionId must be 1..200 characters")
	}
	modelID, ok := payload["modelId"].(string)
	if !ok || modelID == "" || textLen(modelID) > 200 {
		return errors.New("modelId must be 1..200 characters")
	}
	protocol, _ := payload["protocol"].(string)
	if protocol != protocolChat && protocol != protocolResponses {
		return errors.New("protocol is unsupported")
	}
	status, _ := payload["status"].(string)
	switch status {
	case "running", "completed", "failed", "cancelled", "partial", "interrupted":
	default:
		return errors.New("status is unsupported")
	}
	if _, err := time.Parse(time.RFC3339Nano, stringOf(payload["startedAt"])); err != nil {
		return errors.New("startedAt is not an ISO timestamp")
	}
	if model, ok := payload["resolvedModel"]; ok {
		s, _ := model.(string)
		if s == "" || textLen(s) > 200 {
			return errors.New("resolvedModel must be 1..200 characters")
		}
	}
	for _, key := range []string{"conversationId", "turnId", "agentId"} {
		if err := textIDField(payload, key, false); err != nil {
			return err
		}
	}
	if purpose, ok := payload["purpose"]; ok {
		s, _ := purpose.(string)
		if s != "conversation" && s != "unassociated" {
			return errors.New("purpose is unsupported")
		}
	}
	if status == "running" {
		for _, key := range []string{"finishedAt", "inputTokens", "outputTokens", "totalTokens", "cacheReadTokens", "cacheWriteTokens", "reasoningTokens", "usageSource", "mappingVersion"} {
			if _, ok := payload[key]; ok {
				return fmt.Errorf("running record has terminal field %s", key)
			}
		}
		if payload["usageStatus"] != "unknown" {
			return errors.New("running record's usageStatus must be unknown")
		}
		return nil
	}
	if _, err := time.Parse(time.RFC3339Nano, stringOf(payload["finishedAt"])); err != nil {
		return errors.New("finishedAt is not an ISO timestamp")
	}
	for _, key := range []string{"inputTokens", "outputTokens", "totalTokens", "cacheReadTokens", "cacheWriteTokens", "reasoningTokens"} {
		if _, ok := payload[key]; !ok {
			return fmt.Errorf("terminal record is missing %s", key)
		}
		if key != "cacheWriteTokens" && safeInt(payload[key]) == nil && payload[key] != nil {
			return fmt.Errorf("%s is not a safe token count", key)
		}
	}
	if payload["cacheWriteTokens"] != nil {
		return errors.New("cacheWriteTokens must be null")
	}
	usageStatus, _ := payload["usageStatus"].(string)
	if usageStatus != "complete" && usageStatus != "partial" && usageStatus != "unknown" {
		return errors.New("usageStatus is unsupported")
	}
	if payload["usageSource"] != "upstream_proxy" {
		return errors.New("usageSource must be upstream_proxy")
	}
	if !safeIntEqual(payload["mappingVersion"], 1) {
		return errors.New("mappingVersion must be 1")
	}
	switch usageStatus {
	case "unknown":
		for _, key := range []string{"inputTokens", "outputTokens", "totalTokens", "cacheReadTokens", "reasoningTokens"} {
			if payload[key] != nil {
				return fmt.Errorf("%s must be null when usage is unknown", key)
			}
		}
	case "complete":
		if payload["inputTokens"] == nil || payload["outputTokens"] == nil {
			return errors.New("complete usage needs input and output")
		}
	case "partial":
		if payload["inputTokens"] == nil && payload["outputTokens"] == nil && payload["totalTokens"] == nil {
			return errors.New("partial usage needs input, output or total")
		}
	}
	return nil
}

func onlyFields(payload map[string]any, allowed ...string) error {
	ok := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		ok[key] = true
	}
	for key := range payload {
		if !ok[key] {
			return fmt.Errorf("unexpected payload field %q", key)
		}
	}
	return nil
}

func textIDField(payload map[string]any, key string, required bool) error {
	value, ok := payload[key]
	if !ok {
		if required {
			return fmt.Errorf("%s is required", key)
		}
		return nil
	}
	s, _ := value.(string)
	if s == "" || textLen(s) > 200 {
		return fmt.Errorf("%s must be 1..200 characters", key)
	}
	return nil
}

func originField(payload map[string]any) error {
	value, ok := payload["origin"]
	if !ok {
		return nil
	}
	s, _ := value.(string)
	switch s {
	case "human", "system", "delegation", "history_copy":
		return nil
	default:
		return errors.New("origin is unsupported")
	}
}

func timeField(payload map[string]any, key string, required bool) error {
	value, ok := payload[key]
	if !ok {
		if required {
			return fmt.Errorf("%s is required", key)
		}
		return nil
	}
	if _, err := time.Parse(time.RFC3339Nano, stringOf(value)); err != nil {
		return fmt.Errorf("%s is not an ISO timestamp", key)
	}
	return nil
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

func safeInt(v any) *int64 {
	var n int64
	switch x := v.(type) {
	case nil:
		return nil
	case int:
		n = int64(x)
	case int64:
		n = x
	case json.Number:
		// encoding/json keeps JSON numbers as text. Evaluate the exact
		// decimal so a value at the safe-integer boundary is not rounded
		// past it, while still accepting integral forms such as "120.0"
		// and "1.2e2".
		rat, ok := new(big.Rat).SetString(string(x))
		if !ok || !rat.IsInt() || !rat.Num().IsInt64() {
			return nil
		}
		n = rat.Num().Int64()
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 || x > float64(maxSafeInteger) || x != math.Trunc(x) {
			return nil
		}
		n = int64(x)
	default:
		return nil
	}
	if n < 0 || n > maxSafeInteger {
		return nil
	}
	return &n
}

func safeIntEqual(v any, want int64) bool {
	n := safeInt(v)
	return n != nil && *n == want
}

func textLen(s string) int { return utf8.RuneCountInString(s) }

func limitText(s string, max int) string {
	if textLen(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}
