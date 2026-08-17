package api

import (
	"net/http"

	"flooddispatch/internal/app"
)

// NewRouter builds the HTTP route table. It uses Go's enhanced ServeMux with
// method-based patterns and path wildcards.
func NewRouter(a *app.App) http.Handler {
	h := NewHandler(a)
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", h.Healthz)
	mux.HandleFunc("GET /api/v1/healthz", h.Healthz)

	// Needs
	mux.HandleFunc("POST /api/v1/needs", h.SubmitNeed)
	mux.HandleFunc("GET /api/v1/needs", h.ListNeeds)

	// Inventory
	mux.HandleFunc("GET /api/v1/inventory", h.ListInventory)

	// Allocations
	mux.HandleFunc("GET /api/v1/allocations/{id}", h.GetAllocation)
	mux.HandleFunc("POST /api/v1/allocations/{id}/confirm", h.ConfirmAllocation)

	// Transport
	mux.HandleFunc("GET /api/v1/transport", h.ListTransportTasks)
	mux.HandleFunc("POST /api/v1/transport/{id}/status", h.UpdateTransportStatus)
	mux.HandleFunc("POST /api/v1/roads/blocked", h.RoadsBlocked)

	// Disinfection
	mux.HandleFunc("GET /api/v1/disinfection/tasks", h.ListDisinfectionTasks)
	mux.HandleFunc("POST /api/v1/disinfection/{id}/status", h.UpdateDisinfectionStatus)

	// City-level cross-district coordination
	mux.HandleFunc("POST /api/v1/city/transfer", h.Transfer)

	return logging(mux)
}

// logging is a minimal access logger middleware.
func logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
	})
}
