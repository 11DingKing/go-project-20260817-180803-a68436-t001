// Package api exposes the service over HTTP. It parses the caller's role and
// jurisdiction from request headers, delegates business logic to the app
// orchestrator, and enforces hierarchical visibility so each level only sees
// the needs, allocations, transport tasks and disinfection tasks within its
// own jurisdiction (city level sees everything).
package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"

	"flooddispatch/internal/app"
	"flooddispatch/internal/domain"
	"flooddispatch/internal/store"
)

// Handler holds the application dependencies used by HTTP handlers.
type Handler struct {
	app *app.App
}

// NewHandler creates a Handler backed by the given app.
func NewHandler(a *app.App) *Handler {
	return &Handler{app: a}
}

// Principal identifies the caller's role and jurisdiction scope.
type Principal struct {
	Role    domain.Role
	ScopeID string
}

func principalFromRequest(r *http.Request) Principal {
	return Principal{
		Role:    domain.Role(strings.TrimSpace(r.Header.Get("X-Role"))),
		ScopeID: strings.TrimSpace(r.Header.Get("X-Scope-ID")),
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func readJSON(r *http.Request, dst any) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return errors.New("empty request body")
	}
	return json.Unmarshal(body, dst)
}

// canSeeDistrict reports whether a principal may view an entity in the given
// district (used for needs, allocations and disinfection tasks).
func canSeeDistrict(p Principal, districtID string) bool {
	switch p.Role {
	case domain.RoleCityHQ:
		return true
	case domain.RoleDistrictHQ, domain.RoleHealthDept:
		return districtID == p.ScopeID
	}
	return false
}

func canSeeWarehouse(p Principal, warehouseID string) bool {
	if p.Role == domain.RoleCityHQ {
		return true
	}
	return p.Role == domain.RoleWarehouse && warehouseID == p.ScopeID
}

func canSeeTeam(p Principal, teamID string) bool {
	if p.Role == domain.RoleCityHQ {
		return true
	}
	return p.Role == domain.RoleTransportTeam && teamID == p.ScopeID
}

// --- needs ---

type submitNeedRequest struct {
	Items        []domain.NeedItem `json:"items"`
	UrgencyLevel string            `json:"urgency_level"`
}

func (h *Handler) SubmitNeed(w http.ResponseWriter, r *http.Request) {
	p := principalFromRequest(r)
	if p.Role != domain.RoleDistrictHQ && p.Role != domain.RoleCityHQ {
		writeError(w, http.StatusForbidden, "only district or city HQ may submit needs")
		return
	}
	var req submitNeedRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	urgency, ok := domain.ParseUrgency(req.UrgencyLevel)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid urgency_level")
		return
	}
	need := &domain.MaterialNeed{
		DistrictID:   p.ScopeID,
		Items:        req.Items,
		UrgencyLevel: urgency,
		Status:       domain.NeedSubmitted,
	}
	res, err := h.app.SubmitNeed(need, r.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": res})
}

func (h *Handler) ListNeeds(w http.ResponseWriter, r *http.Request) {
	p := principalFromRequest(r)
	needs := make([]*domain.MaterialNeed, 0)
	h.app.Store().View(func(tx *store.Txn) {
		for _, n := range tx.Needs() {
			if canSeeDistrict(p, n.DistrictID) {
				needs = append(needs, n)
			}
		}
	})
	sort.Slice(needs, func(i, j int) bool {
		if !needs[i].SubmittedAt.Equal(needs[j].SubmittedAt) {
			return needs[i].SubmittedAt.After(needs[j].SubmittedAt)
		}
		return needs[i].ID < needs[j].ID
	})
	writeJSON(w, http.StatusOK, map[string]any{"data": needs})
}

// --- inventory ---

func (h *Handler) ListInventory(w http.ResponseWriter, r *http.Request) {
	p := principalFromRequest(r)
	items := make([]*domain.InventoryItem, 0)
	h.app.Store().View(func(tx *store.Txn) {
		for _, it := range tx.Inventory() {
			if canSeeWarehouse(p, it.WarehouseID) {
				items = append(items, it)
			}
		}
	})
	sort.Slice(items, func(i, j int) bool {
		if items[i].WarehouseID != items[j].WarehouseID {
			return items[i].WarehouseID < items[j].WarehouseID
		}
		return items[i].MaterialType < items[j].MaterialType
	})
	writeJSON(w, http.StatusOK, map[string]any{"data": items})
}

// --- allocations ---

func (h *Handler) GetAllocation(w http.ResponseWriter, r *http.Request) {
	p := principalFromRequest(r)
	id := r.PathValue("id")
	var order *domain.AllocationOrder
	visible := false
	h.app.Store().View(func(tx *store.Txn) {
		o := tx.Orders()[id]
		if o == nil {
			return
		}
		if canSeeDistrict(p, o.DistrictID) || canSeeWarehouse(p, o.WarehouseID) {
			order = o
			visible = true
		}
	})
	if !visible || order == nil {
		writeError(w, http.StatusNotFound, "allocation not found or not visible")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": order})
}

func (h *Handler) ConfirmAllocation(w http.ResponseWriter, r *http.Request) {
	p := principalFromRequest(r)
	if p.Role != domain.RoleWarehouse {
		writeError(w, http.StatusForbidden, "only a warehouse may confirm allocations")
		return
	}
	id := r.PathValue("id")
	belongs := false
	h.app.Store().View(func(tx *store.Txn) {
		if o := tx.Orders()[id]; o != nil && o.WarehouseID == p.ScopeID {
			belongs = true
		}
	})
	if !belongs {
		writeError(w, http.StatusForbidden, "allocation does not belong to this warehouse")
		return
	}
	task, err := h.app.ConfirmAllocation(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": task})
}

// --- transport ---

type updateTransportRequest struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

func (h *Handler) UpdateTransportStatus(w http.ResponseWriter, r *http.Request) {
	p := principalFromRequest(r)
	if p.Role != domain.RoleTransportTeam {
		writeError(w, http.StatusForbidden, "only a transport team may update task status")
		return
	}
	id := r.PathValue("id")
	var req updateTransportRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	status, ok := parseTransportStatus(req.Status)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid transport status")
		return
	}
	res, err := h.app.UpdateTransportStatus(id, p.ScopeID, status, req.Reason)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": res})
}

func (h *Handler) ListTransportTasks(w http.ResponseWriter, r *http.Request) {
	p := principalFromRequest(r)
	tasks := make([]*domain.TransportTask, 0)
	h.app.Store().View(func(tx *store.Txn) {
		for _, t := range tx.TransportTasks() {
			if canSeeTeam(p, t.TeamID) {
				tasks = append(tasks, t)
			}
		}
	})
	sort.Slice(tasks, func(i, j int) bool {
		if !tasks[i].CreatedAt.Equal(tasks[j].CreatedAt) {
			return tasks[i].CreatedAt.After(tasks[j].CreatedAt)
		}
		return tasks[i].ID < tasks[j].ID
	})
	writeJSON(w, http.StatusOK, map[string]any{"data": tasks})
}

type roadsBlockedRequest struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}

func (h *Handler) RoadsBlocked(w http.ResponseWriter, r *http.Request) {
	p := principalFromRequest(r)
	if p.Role != domain.RoleTransportTeam && p.Role != domain.RoleCityHQ {
		writeError(w, http.StatusForbidden, "only a transport team or city HQ may report road blockage")
		return
	}
	var req roadsBlockedRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	teamID := p.ScopeID
	if p.Role == domain.RoleCityHQ {
		teamID = ""
		h.app.Store().View(func(tx *store.Txn) {
			if t := tx.TransportTasks()[req.TaskID]; t != nil {
				teamID = t.TeamID
			}
		})
	}
	reason := req.Reason
	if reason == "" {
		reason = "road_blocked"
	}
	res, err := h.app.UpdateTransportStatus(req.TaskID, teamID, domain.TransportFailed, reason)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": res})
}

// --- disinfection ---

func (h *Handler) ListDisinfectionTasks(w http.ResponseWriter, r *http.Request) {
	p := principalFromRequest(r)
	tasks := make([]*domain.DisinfectionTask, 0)
	h.app.Store().View(func(tx *store.Txn) {
		for _, t := range tx.DisinfectionTasks() {
			if canSeeDistrict(p, t.DistrictID) {
				tasks = append(tasks, t)
			}
		}
	})
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].Priority != tasks[j].Priority {
			return tasks[i].Priority > tasks[j].Priority
		}
		if !tasks[i].CreatedAt.Equal(tasks[j].CreatedAt) {
			return tasks[i].CreatedAt.Before(tasks[j].CreatedAt)
		}
		return tasks[i].ID < tasks[j].ID
	})
	writeJSON(w, http.StatusOK, map[string]any{"data": tasks})
}

type updateDisinfectionRequest struct {
	Status string `json:"status"`
}

func (h *Handler) UpdateDisinfectionStatus(w http.ResponseWriter, r *http.Request) {
	p := principalFromRequest(r)
	if p.Role != domain.RoleHealthDept {
		writeError(w, http.StatusForbidden, "only a health department team may update disinfection status")
		return
	}
	id := r.PathValue("id")
	var req updateDisinfectionRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	var err error
	switch req.Status {
	case "in_progress":
		err = h.app.Scheduler().MarkInProgress(id, p.ScopeID)
	case "done":
		err = h.app.Scheduler().MarkDone(id, p.ScopeID)
	default:
		writeError(w, http.StatusBadRequest, "invalid disinfection status")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// --- city transfer ---

type transferRequest struct {
	NeedID string `json:"need_id"`
}

func (h *Handler) Transfer(w http.ResponseWriter, r *http.Request) {
	p := principalFromRequest(r)
	if p.Role != domain.RoleCityHQ {
		writeError(w, http.StatusForbidden, "only city HQ may perform cross-district transfer")
		return
	}
	var req transferRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	res, err := h.app.Transfer(req.NeedID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": res})
}

// --- health ---

func (h *Handler) Healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func parseTransportStatus(s string) (domain.TransportStatus, bool) {
	switch domain.TransportStatus(s) {
	case domain.TransportLoading, domain.TransportInTransit, domain.TransportDelivered, domain.TransportFailed:
		return domain.TransportStatus(s), true
	}
	return "", false
}
