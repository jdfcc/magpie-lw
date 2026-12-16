package gui

import (
	"net/http"

	"github.com/yetone/magpie/internal/pluginrt"
)

// usageReportingService is the read-only view the usage-reporting plugin
// provides while it is active. The GUI deliberately depends on this small
// interface instead of importing the plugin package.
type usageReportingService interface {
	UsageReportingStatus(period string) map[string]any
}

// usageReportingRoutes serves the Usage reporting page's local figures.
// The plugin is optional, so an inactive plugin is an ordinary answer, not
// an HTTP error. This route only reads the plugin's local status; it never
// starts an uploader, recovers records, batches records or opens a network
// connection.
func usageReportingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/usage/reporting", func(rw http.ResponseWriter, r *http.Request) {
		rt := pluginrt.Running()
		if rt == nil {
			writeJSON(rw, map[string]any{
				"available": false,
				"reason":    "usage-reporting is not active",
			})
			return
		}
		service, ok := rt.Service("usage.reporting").(usageReportingService)
		if !ok || service == nil {
			writeJSON(rw, map[string]any{
				"available": false,
				"reason":    "usage-reporting is not active",
			})
			return
		}
		writeJSON(rw, service.UsageReportingStatus(r.URL.Query().Get("period")))
	})
}
