// The Usage reporting page's code (client.js has its markup and hooks):
// run after app.js, whose helpers it shares, and before start.js shows the
// first page. Everything is read from the local reporting route; nothing
// on this page sends a batch or contacts the collector.

const UR_PERIODS = [
  ["today", "Today"],
  ["7d", "7 days"],
  ["30d", "30 days"],
  ["all", "All"],
];

let urPeriod = "7d";
let urData = null;
let urTimer = 0;
let urRead = 0;

function usageReportingMount(main) {
  const box = main.querySelector("#urPeriod");
  if (!box) return;
  box.replaceChildren(
    segs(
      UR_PERIODS.map(([id, name]) => [id, t(name)]),
      urPeriod,
      (id) => {
        urPeriod = id;
        usageReportingLoad();
      },
    ),
  );
  const reload = main.querySelector("#urReload");
  if (reload) {
    reload.title = t("Reload reporting figures");
    reload.onclick = () => usageReportingLoad();
  }
}

function usageReportingOpen(again) {
  if (!urTimer) {
    urTimer = setInterval(() => usageReportingLoad(true), 15000);
  }
  if (urData && !again) usageReportingRender(urData);
  return usageReportingLoad(Boolean(urData));
}

function usageReportingLeave() {
  clearInterval(urTimer);
  urTimer = 0;
}

async function usageReportingLoad(quiet) {
  const body = $("#urBody");
  if (!body) return;
  const seq = ++urRead;
  const reload = $("#urReload");
  if (reload) reload.classList.add("busy");
  if (!urData) usageReportingLoading(body);
  try {
    const next = await api("usage/reporting?period=" + encodeURIComponent(urPeriod));
    if (seq !== urRead) return;
    urData = next;
    usageReportingRender(next);
  } catch {
    if (seq !== urRead) return;
    if (!urData) usageReportingReadError(body);
    else if (!quiet) usageReportingReadError(body, urData);
  } finally {
    if (seq === urRead && reload) reload.classList.remove("busy");
  }
}

function usageReportingLoading(body) {
  body.replaceChildren(el("div", "ur-loading", t("Reading the local reporting figures…")));
}

function usageReportingReadError(body, keep) {
  const nodes = [];
  if (keep) nodes.push(usageReportingRender(keep, true));
  const alert = urAlert(
    t("The local reporting figures couldn't be read."),
    "bad",
  );
  alert.append(el("div", "ur-alert-sub", t("Nothing was changed. The reporting store stays as it was.")));
  nodes.push(alert);
  body.replaceChildren(...nodes);
}

function usageReportingRender(data, into) {
  const body = into ? el("div") : $("#urBody");
  if (!body) return;
  body.replaceChildren();
  if (!data || data.available !== true) {
    const empty = urCard(t("The usage-reporting plugin is not active in this window."));
    empty.body.append(
      el(
        "p",
        "ur-none",
        t("Turn the plugin on under Plugins to record model-request usage for the selected providers."),
      ),
    );
    if (data?.reason) empty.body.append(el("code", "ur-code", String(data.reason)));
    body.append(empty.el);
    if (into) return body;
    return;
  }

  const cfg = data.config || {};
  const sender = data.uploader || {};
  const queue = data.queue || {};
  const usage = data.usage || {};

  const pills = el("div", "ur-pills");
  pills.append(
    urPill(cfg.enabled ? t("Reporting is on") : t("Reporting is off"), cfg.enabled ? "good" : "off"),
    urPill(
      cfg.valid ? t("Configuration is ready") : t("Configuration needs attention"),
      cfg.valid ? "good" : "warn",
    ),
    urPill(urSenderLabel(sender).text, urSenderLabel(sender).kind),
  );
  body.append(pills);

  if (data.readError) {
    body.append(
      urAlert(
        t("The local reporting database reported a read error. The figures below are empty and no rows were changed."),
        "warn",
      ),
    );
  }

  body.append(usageReportingKpis(usage));

  const requests = Number(usage.requests) || 0;
  if (!requests) {
    body.append(el("p", "ur-empty-line", t("No model-request usage has been recorded for this period.")));
  }

  const top = el("div", "ur-grid");
  top.append(usageReportingConfigCard(cfg), usageReportingSenderCard(sender));
  body.append(top, usageReportingQueueCard(queue, data.ack || {}));

  const ranks = el("div", "ur-grid");
  ranks.append(
    usageReportingRankCard(t("Reported turns by conversation"), data.byConversation),
    usageReportingRankCard(t("Reported usage by provider"), data.byProvider),
    usageReportingRankCard(t("Reported usage by model"), data.byModel),
    usageReportingRankCard(t("Reported usage by protocol"), data.byProtocol),
    usageReportingRankCard(t("Reported requests by status"), data.byStatus),
    usageReportingRankCard(t("Reported requests by usage status"), data.byUsageStatus),
  );
  body.append(ranks, usageReportingRecentCard(data.recent));

  const foot = el("div", "ur-foot");
  foot.append(
    el("span", "", t("Figures read {time}", { time: urWhen(data.generatedAt) })),
    el("span", "", t("This page reads again every 15 seconds while it stays open.")),
  );
  body.append(foot);
  if (into) return body;
}

function usageReportingKpis(usage) {
  const requests = Number(usage.requests) || 0;
  const total = Number(usage.totalTokens) || 0;
  const cacheRead = Number(usage.cacheReadTokens) || 0;
  const samples = Number(usage.latencySamples) || 0;
  const sessions = Number(usage.sessions) || 0;
  const running = Number(usage.running) || 0;
  const turns = Number(usage.turns) || 0;
  const runningTurns = Number(usage.runningTurns) || 0;
  const success = Number(usage.successRate) || 0;

  const cards = [
    urKpi(
      t("Reported requests"),
      fmtN(requests),
      running > 0 ? t("{n} still running", { n: fmtN(running) }) : "",
    ),
    urKpi(t("Reported conversations"), fmtN(usage.conversations)),
    urKpi(t("Reported messages"), fmtN(usage.messages)),
    urKpi(t("Reported user messages"), fmtN(usage.userMessages)),
    urKpi(t("Reported assistant replies"), fmtN(usage.assistantReplies)),
    urKpi(
      t("Reported turns"),
      fmtN(turns),
      runningTurns > 0 ? t("{n} still running", { n: fmtN(runningTurns) }) : "",
    ),
    urKpi(t("Ledger sessions"), fmtN(sessions)),
    urKpi(t("Reported input tokens"), fmtN(usage.inputTokens)),
    urKpi(t("Reported output tokens"), fmtN(usage.outputTokens)),
    urKpi(t("Reported total tokens"), fmtN(total)),
    urKpi(t("Cache-read tokens"), fmtN(cacheRead)),
    urKpi(t("Reasoning tokens"), fmtN(usage.reasoningTokens)),
    urKpi(
      t("Average answered latency"),
      samples ? urMillis(usage.averageMillis) : "—",
      samples ? t("{n} answered calls timed", { n: fmtN(samples) }) : t("No answered calls were timed"),
    ),
    urKpi(t("P95 answered latency"), samples ? urMillis(usage.p95Millis) : "—"),
    urKpi(
      t("Ledger success rate"),
      sessions || samples || requests ? urPercent(success) : "—",
    ),
    urKpi(
      t("Average tokens per reported request"),
      requests ? fmtN(Math.round(total / requests)) : "—",
    ),
    urKpi(
      t("Cache-read share of reported tokens"),
      total ? urPercent(cacheRead / total) : "—",
    ),
  ];
  const grid = el("div", "ur-kpis");
  grid.append(...cards);
  return grid;
}

function usageReportingConfigCard(cfg) {
  const card = urCard(t("Reporting configuration"));
  const selected = Array.isArray(cfg.providers) ? cfg.providers : [];
  card.body.append(
    urKV(t("Collector endpoint"), urCode(cfg.endpoint)),
    urKV(t("Batch path"), urCode(cfg.batchPath)),
    urKV(t("Runtime ID"), urCode(cfg.runtimeId)),
    urKV(t("Owner binding"), urCode(cfg.ownerBinding)),
    urKV(t("Destination fingerprint"), urCode(cfg.destinationFingerprint)),
    urKV(t("Local reporting source"), urCode(cfg.sourceId)),
    urKV(t("Usage source ID"), urCode(cfg.configuredSourceId || cfg.sourceId)),
    urKV(t("Agent ID"), urCode(cfg.agentId)),
    urKV(t("Connection ID"), urCode(cfg.connectionId)),
    urKV(t("Credential"), cfg.credentialSet ? t("Credential is set") : t("No credential is set")),
  );
  const chips = el("div", "ur-chips");
  if (selected.length) {
    for (const id of selected) chips.append(el("code", "ur-chip", String(id)));
  } else {
    chips.append(el("span", "ur-muted", t("No provider is selected.")));
  }
  card.body.append(urKV(t("Selected providers"), chips));
  if (!cfg.valid) {
    const alert = urAlert(t("The saved reporting settings can't be used yet."), "warn");
    if (cfg.invalidReason) alert.append(el("code", "ur-code", String(cfg.invalidReason)));
    card.body.append(alert);
  }
  if (!cfg.enabled) {
    card.body.append(
      el(
        "p",
        "ur-caption",
        t("Reporting is off, so new requests aren't recorded and nothing is uploaded."),
      ),
    );
  }
  return card.el;
}

function usageReportingSenderCard(sender) {
  const card = urCard(t("Sender state"));
  const state = urSenderLabel(sender);
  card.body.append(urKV(t("Sender state"), urPill(state.text, state.kind)));
  card.body.append(
    urKV(t("Failed attempts"), fmtN(sender.failures || 0)),
    urKV(t("Last attempt"), urWhen(sender.lastAttemptAt)),
    urKV(t("Last successful upload"), urWhen(sender.lastSuccessAt)),
    urKV(t("Last upload error"), urWhen(sender.lastErrorAt)),
    urKV(t("Last error code"), urCode(sender.lastErrorCode)),
  );
  if (sender.suspended) {
    card.body.append(
      urAlert(
        t("The collector answered 401 or 403, so the sender stopped. Recording continues. Uploads resume after the collector destination or owner binding changes."),
        "bad",
      ),
    );
  } else if (Number(sender.failures) > 0) {
    card.body.append(
      urAlert(
        t("The sender is backing off after failed attempts. Recording continues while it waits."),
        "warn",
      ),
    );
  } else if (!sender.lastAttemptAt) {
    card.body.append(el("p", "ur-caption", t("The sender hasn't attempted an upload yet.")));
  }
  return card.el;
}

function usageReportingQueueCard(queue, ack) {
  const card = urCard(t("Reporting queue"));
  const mini = el("div", "ur-mini");
  for (const [label, value] of [
    [t("Pending records"), fmtN(queue.pending || 0)],
    [t("Quarantined records"), fmtN(queue.quarantined || 0)],
    [t("Pending bytes"), fmtBytes(queue.pendingBytes || 0)],
    [t("Quarantined bytes"), fmtBytes(queue.quarantinedBytes || 0)],
    [t("Stored records"), fmtN(queue.totalRecords || 0)],
    [t("Stored bytes"), fmtBytes(queue.totalBytes || 0)],
  ]) {
    const box = el("div", "ur-mini-box");
    box.append(el("span", "k", label), el("span", "v", value));
    mini.append(box);
  }
  card.body.append(mini);
  card.body.append(
    urCapacity(
      t("Record capacity"),
      Number(queue.totalRecords) || 0,
      Number(queue.capacityRecords) || 0,
      fmtN,
    ),
    urCapacity(
      t("Byte capacity"),
      Number(queue.totalBytes) || 0,
      Number(queue.capacityBytes) || 0,
      fmtBytes,
    ),
  );
  card.body.append(
    urKV(t("Dropped by retention"), fmtN(queue.dropped || 0)),
    urKV(t("Oldest pending record"), urWhen(queue.oldestPendingAt)),
    urKV(t("Last collector acknowledgement"), urWhen(queue.lastAckAt)),
    urKV(t("Records for another destination"), fmtN(queue.otherDestinationRecords || 0)),
  );
  card.body.append(
    el("h3", "ur-subhead", t("Collector acknowledgements")),
    urKV(t("Accepted"), fmtN(ack.accepted || 0)),
    urKV(t("Duplicate"), fmtN(ack.duplicate || 0)),
    urKV(t("Obsolete"), fmtN(ack.obsolete || 0)),
    urKV(t("Rejected"), fmtN(ack.rejected || 0)),
  );
  if (Number(queue.otherDestinationRecords) > 0) {
    card.body.append(
      urAlert(
        t("Records for another destination stay stored. The current collector receives only records saved for its destination."),
        "warn",
      ),
    );
  }
  return card.el;
}

function usageReportingRankCard(title, rows) {
  const card = urCard(title);
  const list = Array.isArray(rows) ? rows : [];
  if (!list.length) {
    card.body.append(el("p", "ur-none", t("No rows in this period.")));
    return card.el;
  }
  let max = 0;
  for (const row of list) max = Math.max(max, Number(row.count) || 0);
  const rank = el("div", "ur-rank");
  for (const row of list) {
    const key = String(row.key ?? "unknown");
    const count = Number(row.count) || 0;
    const tokens = Number(row.totalTokens) || 0;
    const line = el("div", "ur-rank-row");
    const name = el("span", "ur-rank-key", key);
    name.title = key;
    const track = el("div", "ur-rank-track");
    const bar = el("i");
    bar.style.width = (max ? (count / max) * 100 : 0).toFixed(1) + "%";
    track.append(bar);
    const num = el("span", "ur-rank-num");
    num.append(el("b", "", fmtN(count)), document.createTextNode(" · " + fmtN(tokens) + " " + t("Tokens")));
    const latest = Number(row.latestTurn) || 0;
    if (latest > 0) {
      num.append(document.createTextNode(" · " + t("Latest turn") + " #" + fmtN(latest)));
    }
    line.append(name, track, num);
    rank.append(line);
  }
  card.body.append(rank);
  return card.el;
}

function usageReportingRecentCard(rows) {
  const card = urCard(t("Latest reported requests"));
  const list = Array.isArray(rows) ? rows : [];
  if (!list.length) {
    card.body.append(el("p", "ur-none", t("No recent model-request records.")));
    return card.el;
  }
  const wrap = el("div", "ur-table-wrap");
  const table = el("table", "ur-table");
  const head = el("thead");
  const headRow = el("tr");
  for (const name of [
    t("Reported at"),
    t("Conversation ID"),
    t("Turn"),
    t("Reported provider"),
    t("Reported model"),
    t("Reported protocol"),
    t("Reported outcome"),
    t("Token completeness"),
    t("Reported tokens"),
    t("Record revision"),
  ]) {
    headRow.append(el("th", "", name));
  }
  head.append(headRow);
  const body = el("tbody");
  for (const row of list) {
    const tr = el("tr");
    tr.append(
      el("td", "ur-nowrap", urWhen(row.at)),
      el("td", "ur-nowrap", urConversation(row.conversationId)),
      el("td", "ur-num", urTurn(row.turnOrdinal)),
      el("td", "", urCode(row.provider)),
      el("td", "", urCode(row.model)),
      el("td", "", urCode(row.protocol)),
      el("td", "", urBadge(row.status)),
      el("td", "", urBadge(row.usageStatus)),
      el("td", "ur-nowrap", urTokens(row)),
      el("td", "ur-num", String(row.revision ?? "")),
    );
    body.append(tr);
  }
  table.append(head, body);
  wrap.append(table);
  card.body.append(wrap);
  return card.el;
}

function urSenderLabel(sender) {
  if (sender.suspended) return { text: t("Sender is paused after an authorization error"), kind: "bad" };
  if (sender.inFlight) return { text: t("A batch is being sent now"), kind: "info" };
  if (!sender.running) return { text: t("Sender is stopped"), kind: "off" };
  if (Number(sender.failures) > 0) return { text: t("Sender is waiting before the next attempt"), kind: "warn" };
  return { text: t("Sender is ready"), kind: "good" };
}

function urKpi(label, value, hint) {
  const box = el("div", "ur-kpi");
  box.append(el("div", "k", label), el("div", "v", value));
  if (hint) box.append(el("div", "h", hint));
  return box;
}

function urCard(title) {
  const section = el("section", "ur-card");
  const head = el("div", "ur-card-head");
  head.append(el("h3", "", title));
  const body = el("div", "ur-card-body");
  section.append(head, body);
  return { el: section, body };
}

function urKV(label, value) {
  const row = el("div", "ur-kv");
  row.append(el("span", "k", label));
  const box = el("span", "v");
  if (value instanceof Node) box.append(value);
  else box.textContent = value === undefined || value === null || value === "" ? "—" : String(value);
  row.append(box);
  return row;
}

function urPill(text, kind) {
  return el("span", "ur-pill " + (kind || "off"), text);
}

function urBadge(value) {
  const text = value === undefined || value === null || value === "" ? "unknown" : String(value);
  const kind =
    text === "completed" || text === "complete"
      ? "good"
      : text === "failed"
        ? "bad"
        : text === "cancelled" || text === "partial" || text === "interrupted"
          ? "warn"
          : text === "running"
            ? "info"
            : "off";
  return el("span", "ur-badge " + kind, text);
}

function urAlert(text, kind) {
  return el("div", "ur-alert " + (kind || "warn"), text);
}

function urCapacity(label, used, capacity, format) {
  const box = el("div", "ur-cap");
  const percent = capacity > 0 ? Math.min(100, (used / capacity) * 100) : 0;
  const head = el("div", "ur-cap-head");
  head.append(
    el("span", "k", label),
    el("span", "v", format(used) + " / " + format(capacity) + " · " + percent.toFixed(1) + "%"),
  );
  const track = el("div", "ur-cap-track");
  const bar = el("i");
  bar.style.width = percent.toFixed(1) + "%";
  if (percent >= 80) bar.classList.add("hot");
  track.append(bar);
  box.append(head, track);
  return box;
}

function urCode(value) {
  if (value === undefined || value === null || value === "") return "—";
  return el("code", "ur-code", String(value));
}

function urConversation(value) {
  const id = String(value || "");
  if (!id) return "—";
  const short = id.length > 18 ? id.slice(0, 8) + "…" + id.slice(-6) : id;
  const node = el("code", "ur-code", short);
  node.title = id;
  return node;
}

function urTurn(value) {
  const ordinal = Number(value) || 0;
  if (ordinal <= 0) {
    const node = el("span", "ur-muted", "—");
    node.title = t("Unknown turn");
    return node;
  }
  return el("span", "", "#" + fmtN(ordinal));
}

function urWhen(value) {
  if (!value) return "—";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "—";
  return stamp(value) + " · " + ago(value);
}

function urMillis(value) {
  const ms = Number(value) || 0;
  if (ms < 1000) return Math.round(ms) + " ms";
  return (ms / 1000).toFixed(2) + " s";
}

function urPercent(value) {
  return (Number(value) * 100).toFixed(1) + "%";
}

function urTokens(row) {
  const one = (n) => (n === undefined || n === null ? "—" : fmtN(n));
  return one(row.inputTokens) + " / " + one(row.outputTokens) + " / " + one(row.totalTokens);
}
