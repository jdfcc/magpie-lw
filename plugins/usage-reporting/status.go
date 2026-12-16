package usagereporting

import (
	"math"
	"sort"
	"time"

	"github.com/yetone/magpie/internal/usage"
)

// UsageReportingStatus is the Usage reporting page's read-only view of
// the local store. It never creates the database, recovers records,
// batches, uploads, or changes any row. The gateway ledger is read for
// sessions and latency; the SQLite store supplies model-request usage,
// queue state and the latest records.
func (p *runtimePlugin) UsageReportingStatus(period string) map[string]any {
	now := time.Now()
	since, period := reportingSince(period, now)
	cfg, loaded := p.cfg.current()
	stats, readErr := p.store.reportingStats(
		cfg.runtimeID, cfg.ownerBinding, cfg.destinationFingerprint, since,
	)
	if readErr != nil {
		stats = emptyReportingStats()
	}
	sessions, averageMillis, p95Millis, latencySamples, successRate :=
		reportingLedger(cfg, since)

	out := map[string]any{
		"available":   true,
		"generatedAt": timestamp(now),
		"period":      period,
		"since":       optionalTimestamp(since),
		"config":      reportingConfig(cfg, loaded, stats.SourceID),
		"uploader":    p.uploader.snapshot(),
		"queue": map[string]any{
			"pending":                 stats.Pending,
			"quarantined":             stats.Quarantined,
			"pendingBytes":            stats.PendingBytes,
			"quarantinedBytes":        stats.QuarantinedBytes,
			"dropped":                 stats.Dropped,
			"lastAckAt":               stats.LastAck,
			"oldestPendingAt":         stats.OldestPendingAt,
			"otherDestinationRecords": stats.OtherDestinationRecords,
			"totalRecords":            stats.TotalRecords,
			"totalBytes":              stats.TotalBytes,
			"capacityRecords":         maxOutboxRows,
			"capacityBytes":           maxOutboxBytes,
		},
		"ack": map[string]any{
			"accepted":  stats.Accepted,
			"duplicate": stats.Duplicate,
			"obsolete":  stats.Obsolete,
			"rejected":  stats.Rejected,
		},
		"usage": map[string]any{
			"requests":         stats.Usage.Requests,
			"running":          stats.Usage.Running,
			"conversations":    stats.Usage.Conversations,
			"messages":         stats.Usage.Messages,
			"userMessages":     stats.Usage.UserMessages,
			"assistantReplies": stats.Usage.AssistantReplies,
			"turns":            stats.Usage.Turns,
			"runningTurns":     stats.Usage.RunningTurns,
			"statuses":         stats.Usage.Statuses,
			"usageStatuses":    stats.Usage.UsageStatuses,
			"inputTokens":      stats.Usage.InputTokens,
			"outputTokens":     stats.Usage.OutputTokens,
			"totalTokens":      stats.Usage.TotalTokens,
			"cacheReadTokens":  stats.Usage.CacheRead,
			"reasoningTokens":  stats.Usage.Reasoning,
			"sessions":         sessions,
			"averageMillis":    averageMillis,
			"p95Millis":        p95Millis,
			"latencySamples":   latencySamples,
			"successRate":      successRate,
		},
		"byConversation": stats.ByConversation,
		"byProvider":     stats.ByProvider,
		"byModel":        stats.ByModel,
		"byProtocol":     stats.ByProtocol,
		"byStatus":       stats.ByStatus,
		"byUsageStatus":  stats.ByUsageStatus,
		"recent":         stats.Recent,
	}
	if readErr != nil {
		out["readError"] = "read_failed"
	}
	return out
}

// reportingSince turns the page's period into a start time. A period the
// page doesn't know is the last seven days.
func reportingSince(period string, now time.Time) (time.Time, string) {
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	switch period {
	case "today":
		return today, period
	case "30d":
		return today.AddDate(0, 0, -29), period
	case "all":
		return time.Time{}, period
	default:
		return today.AddDate(0, 0, -6), "7d"
	}
}

// reportingConfig is what the page may show of the saved settings. The
// credential itself and the endpoint's path, query and fragment stay out.
func reportingConfig(cfg configSnapshot, loaded bool, sourceID string) map[string]any {
	providers := make([]string, 0, len(cfg.selectedProviders))
	for id := range cfg.selectedProviders {
		providers = append(providers, id)
	}
	sort.Strings(providers)
	fingerprint := cfg.destinationFingerprint
	if len(fingerprint) > 12 {
		fingerprint = fingerprint[:12]
	}
	valid, reason := cfg.valid, cfg.invalidReason
	if !loaded {
		valid, reason = false, "configuration is not readable"
	}
	return map[string]any{
		"enabled":                cfg.enabled,
		"valid":                  valid,
		"invalidReason":          reason,
		"providers":              providers,
		"endpoint":               endpointOrigin(cfg.endpoint),
		"batchPath":              cfg.batchPath,
		"runtimeId":              cfg.runtimeID,
		"ownerBinding":           cfg.ownerBinding,
		"destinationFingerprint": fingerprint,
		"sourceId":               sourceID,
		"configuredSourceId":     cfg.sourceID,
		"agentId":                cfg.agentID,
		"connectionId":           cfg.connectionID,
		"credentialSet":          cfg.runtimeCredential != "",
	}
}

// reportingLedger counts sessions and latency from the gateway's local
// ledger. It is intentionally wider than the reported model_request rows:
// every answered call of a selected provider in the period counts.
func reportingLedger(cfg configSnapshot, since time.Time) (
	sessions int64, averageMillis, p95Millis float64, samples int64, successRate float64,
) {
	seen := map[string]struct{}{}
	latencies := make([]int64, 0, 256)
	var total, answered int64
	usage.Visit(since, func(r usage.Record) {
		if !cfg.selected(r.Provider) || r.IsProbe() || r.IsRejected() {
			return
		}
		total++
		if r.Session != "" {
			seen[r.Session] = struct{}{}
		}
		if r.Answered() {
			answered++
			latencies = append(latencies, r.Millis)
		}
	})
	sessions = int64(len(seen))
	samples = int64(len(latencies))
	if samples > 0 {
		var sum int64
		for _, ms := range latencies {
			sum += ms
		}
		averageMillis = float64(sum) / float64(samples)
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		rank := int(math.Ceil(0.95*float64(samples))) - 1
		if rank < 0 {
			rank = 0
		}
		p95Millis = float64(latencies[rank])
	}
	if total > 0 {
		successRate = float64(answered) / float64(total)
	}
	return sessions, averageMillis, p95Millis, samples, successRate
}
