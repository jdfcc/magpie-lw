// The Usage reporting page: what the selected providers have reported,
// the local queue and sender, and the latest model-request records. Its
// words are in i18n.js beside this file; page.js, loaded after app.js,
// does the reading and drawing.
magpie.plugin("usage-reporting", (ctx) => {
  ctx.slots.add("page", {
    key: "usage-reporting",
    title: "Usage reporting",
    html: `
  <div class="ur-page">
    <div class="ur-head">
      <div class="ur-lead">
        <h1 class="ur-title" data-t>Usage reporting</h1>
        <p class="ur-sub" data-t>Model-request usage recorded for the selected providers, taken from this computer's reporting store and gateway ledger.</p>
      </div>
      <div class="ur-tools">
        <div id="urPeriod"></div>
        <button class="icon ur-reload" id="urReload" type="button" aria-label="Reload reporting figures" data-tt="Reload reporting figures">
          <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M13.5 8a5.5 5.5 0 1 1-1.6-3.9M13.5 2.5v3h-3"/></svg>
        </button>
      </div>
    </div>
    <div class="ur-notes">
      <p class="ur-note ur-readonly" data-t>Read-only: figures are read from the local ledger and SQLite store. Nothing here uploads a batch, recovers a record, or contacts the collector.</p>
      <p class="ur-note" data-t>Ledger sessions and latency are wider than reported model-request rows: they include selected-provider calls in protocols this integration doesn't report.</p>
      <p class="ur-note" data-t>Reported conversations and turns are derived from observed HTTP requests. A turn is finished when the next user turn is observed; a turn still running at shutdown is recovered as interrupted.</p>
    </div>
    <div id="urBody" class="ur-body" aria-live="polite"></div>
  </div>
`,
    mount(main) { usageReportingMount(main); },
    open() { return usageReportingOpen(); },
    refresh(again) { return usageReportingOpen(again); },
    reload() { return usageReportingOpen(true); },
    leave() { usageReportingLeave(); },
  });
});
