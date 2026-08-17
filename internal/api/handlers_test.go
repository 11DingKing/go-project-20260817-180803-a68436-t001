package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flooddispatch/internal/app"
	"flooddispatch/internal/domain"
	"flooddispatch/internal/store"
)

func newTestApp(t *testing.T) *app.App {
	t.Helper()
	a, err := app.New(app.Config{
		ListenAddr:              ":0",
		DataFile:                "",
		SnapshotIntervalSeconds: 0,
		EpidemicIntervalSeconds: 0,
		TransportTaskTimeout:    10 * time.Minute,
		DisinfectionTaskTimeout: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	return a
}

func do(t *testing.T, h http.Handler, method, path, role, scope string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if role != "" {
		req.Header.Set("X-Role", role)
	}
	if scope != "" {
		req.Header.Set("X-Scope-ID", scope)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeData(t *testing.T, rec *httptest.ResponseRecorder, target any) {
	t.Helper()
	var envelope struct {
		Data any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v (body=%s)", err, rec.Body.String())
	}
	raw, _ := json.Marshal(envelope.Data)
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatalf("decode data: %v", err)
	}
}

func mustJSON(t *testing.T, v any) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		t.Fatalf("encode body: %v", err)
	}
	return &buf
}

func otherTeam(teamID string) string {
	if teamID == "T1" {
		return "T2"
	}
	return "T1"
}

func invBy(t *testing.T, a *app.App, key string) *domain.InventoryItem {
	t.Helper()
	var got *domain.InventoryItem
	a.Store().View(func(tx *store.Txn) { got = tx.Inventory()[key] })
	if got == nil {
		t.Fatalf("inventory %s not found", key)
	}
	return got
}

func needCount(t *testing.T, a *app.App) int {
	t.Helper()
	var n int
	a.Store().View(func(tx *store.Txn) { n = len(tx.Needs()) })
	return n
}

func TestAPISubmitNeedAndAllocate(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	h := NewRouter(a)
	rec := do(t, h, "POST", "/api/v1/needs", "district_hq", "D1",
		map[string]any{"items": []map[string]any{{"material_type": "water_pump", "quantity": 5}}, "urgency_level": "critical"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var res struct {
		Need       *domain.MaterialNeed    `json:"need"`
		Allocation *domain.AllocationOrder `json:"allocation"`
		Pending    bool                    `json:"pending"`
	}
	decodeData(t, rec, &res)
	if res.Allocation == nil {
		t.Fatal("expected an allocation order")
	}
	if res.Allocation.WarehouseID != "W1" {
		t.Fatalf("expected W1, got %s", res.Allocation.WarehouseID)
	}
	if got := invBy(t, a, "W1:water_pump").Locked; got != 5 {
		t.Fatalf("expected 5 locked, got %d", got)
	}
}

func TestAPIRoleBasedVisibility(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	h := NewRouter(a)
	do(t, h, "POST", "/api/v1/needs", "district_hq", "D1",
		map[string]any{"items": []map[string]any{{"material_type": "water_pump", "quantity": 1}}, "urgency_level": "high"})
	do(t, h, "POST", "/api/v1/needs", "district_hq", "D2",
		map[string]any{"items": []map[string]any{{"material_type": "water_pump", "quantity": 1}}, "urgency_level": "high"})

	rec := do(t, h, "GET", "/api/v1/needs", "district_hq", "D1", nil)
	var d1needs []*domain.MaterialNeed
	decodeData(t, rec, &d1needs)
	if len(d1needs) != 1 || d1needs[0].DistrictID != "D1" {
		t.Fatalf("D1 should see only its own need, got %+v", d1needs)
	}

	rec = do(t, h, "GET", "/api/v1/needs", "city_hq", "", nil)
	var allNeeds []*domain.MaterialNeed
	decodeData(t, rec, &allNeeds)
	if len(allNeeds) != 2 {
		t.Fatalf("city HQ should see 2 needs, got %d", len(allNeeds))
	}

	rec = do(t, h, "GET", "/api/v1/inventory", "warehouse", "W1", nil)
	var w1inv []*domain.InventoryItem
	decodeData(t, rec, &w1inv)
	for _, it := range w1inv {
		if it.WarehouseID != "W1" {
			t.Fatalf("W1 should only see W1 inventory, got %s", it.WarehouseID)
		}
	}
	if len(w1inv) == 0 {
		t.Fatal("W1 should see its inventory")
	}

	rec = do(t, h, "POST", "/api/v1/needs", "transport_team", "T1",
		map[string]any{"items": []map[string]any{{"material_type": "water_pump", "quantity": 1}}, "urgency_level": "high"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("transport team should be forbidden from submitting needs, got %d", rec.Code)
	}
}

func TestAPIWarehouseConfirmAndTransportDeliver(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	h := NewRouter(a)
	rec := do(t, h, "POST", "/api/v1/needs", "district_hq", "D1",
		map[string]any{"items": []map[string]any{{"material_type": "lifeboat", "quantity": 2}}, "urgency_level": "high"})
	var res struct {
		Allocation *domain.AllocationOrder `json:"allocation"`
	}
	decodeData(t, rec, &res)
	orderID := res.Allocation.ID

	rec = do(t, h, "POST", "/api/v1/allocations/"+orderID+"/confirm", "warehouse", "W1", nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("confirm: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var task domain.TransportTask
	decodeData(t, rec, &task)
	teamID := task.TeamID

	rec = do(t, h, "POST", "/api/v1/transport/"+task.ID+"/status", "transport_team", otherTeam(teamID), map[string]any{"status": "loading"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong team should be rejected, got %d", rec.Code)
	}
	for _, st := range []string{"loading", "in_transit", "delivered"} {
		rec = do(t, h, "POST", "/api/v1/transport/"+task.ID+"/status", "transport_team", teamID, map[string]any{"status": st})
		if rec.Code != http.StatusOK {
			t.Fatalf("status %s: expected 200, got %d: %s", st, rec.Code, rec.Body.String())
		}
	}
	if got := invBy(t, a, "W1:lifeboat").Total; got != 50-2 {
		t.Fatalf("expected total 48 after delivery, got %d", got)
	}
}

func TestAPIIdempotencyKey(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	h := NewRouter(a)
	body := map[string]any{"items": []map[string]any{{"material_type": "water_pump", "quantity": 3}}, "urgency_level": "high"}

	req := httptest.NewRequest("POST", "/api/v1/needs", mustJSON(t, body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Role", "district_hq")
	req.Header.Set("X-Scope-ID", "D1")
	req.Header.Set("Idempotency-Key", "req-key-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first submit: %d", rec.Code)
	}
	var first struct {
		Need *domain.MaterialNeed `json:"need"`
	}
	decodeData(t, rec, &first)
	firstID := first.Need.ID

	req2 := httptest.NewRequest("POST", "/api/v1/needs", mustJSON(t, body))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Role", "district_hq")
	req2.Header.Set("X-Scope-ID", "D1")
	req2.Header.Set("Idempotency-Key", "req-key-1")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	var second struct {
		Need *domain.MaterialNeed `json:"need"`
	}
	decodeData(t, rec2, &second)
	if second.Need.ID != firstID {
		t.Fatalf("idempotency should return same need id; first=%s second=%s", firstID, second.Need.ID)
	}
	if got := needCount(t, a); got != 1 {
		t.Fatalf("expected 1 need after idempotent resubmit, got %d", got)
	}
}

func TestAPIRoadBlockedReassign(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	h := NewRouter(a)
	rec := do(t, h, "POST", "/api/v1/needs", "district_hq", "D1",
		map[string]any{"items": []map[string]any{{"material_type": "water_pump", "quantity": 4}}, "urgency_level": "critical"})
	var res struct {
		Allocation *domain.AllocationOrder `json:"allocation"`
	}
	decodeData(t, rec, &res)
	orderID := res.Allocation.ID

	rec = do(t, h, "POST", "/api/v1/allocations/"+orderID+"/confirm", "warehouse", "W1", nil)
	var task domain.TransportTask
	decodeData(t, rec, &task)
	teamID := task.TeamID

	do(t, h, "POST", "/api/v1/transport/"+task.ID+"/status", "transport_team", teamID, map[string]any{"status": "loading"})
	do(t, h, "POST", "/api/v1/transport/"+task.ID+"/status", "transport_team", teamID, map[string]any{"status": "in_transit"})

	rec = do(t, h, "POST", "/api/v1/roads/blocked", "transport_team", teamID,
		map[string]any{"task_id": task.ID, "reason": "bridge_washed_out"})
	if rec.Code != http.StatusOK {
		t.Fatalf("road blocked: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var upd struct {
		Task       *domain.TransportTask `json:"task"`
		Reassigned *domain.TransportTask `json:"reassigned"`
	}
	decodeData(t, rec, &upd)
	if upd.Reassigned == nil {
		t.Fatal("expected a reassigned transport task")
	}
	if upd.Reassigned.TeamID == teamID {
		t.Fatal("reassigned task should use a different team")
	}
	inv := invBy(t, a, "W1:water_pump")
	if inv.Locked != 4 {
		t.Fatalf("expected 4 re-locked after reassign, got %d", inv.Locked)
	}
	if inv.Total != 200 {
		t.Fatalf("expected total unchanged 200, got %d", inv.Total)
	}
}

func TestAPITransferCrossDistrict(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	h := NewRouter(a)
	// Exhaust W2 (the only serving warehouse for D3) so the need goes pending.
	a.Store().Mutate(func(tx *store.Txn) {
		tx.Inventory()["W2:water_pump"].Locked = tx.Inventory()["W2:water_pump"].Total
	})

	rec := do(t, h, "POST", "/api/v1/needs", "district_hq", "D3",
		map[string]any{"items": []map[string]any{{"material_type": "water_pump", "quantity": 200}}, "urgency_level": "critical"})
	var res struct {
		Pending bool                 `json:"pending"`
		Need    *domain.MaterialNeed `json:"need"`
	}
	decodeData(t, rec, &res)
	if !res.Pending {
		t.Fatal("need should be pending (W2 exhausted)")
	}
	needID := res.Need.ID

	rec = do(t, h, "POST", "/api/v1/city/transfer", "district_hq", "D3", map[string]any{"need_id": needID})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-city transfer should be forbidden, got %d", rec.Code)
	}
	rec = do(t, h, "POST", "/api/v1/city/transfer", "city_hq", "", map[string]any{"need_id": needID})
	if rec.Code != http.StatusOK {
		t.Fatalf("transfer: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var tres struct {
		Allocation *domain.AllocationOrder `json:"allocation"`
	}
	decodeData(t, rec, &tres)
	if tres.Allocation == nil || tres.Allocation.WarehouseID != "W1" {
		t.Fatalf("expected cross-district allocation at W1, got %+v", tres.Allocation)
	}
}

func TestAPIInvalidUrgency(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	h := NewRouter(a)
	rec := do(t, h, "POST", "/api/v1/needs", "district_hq", "D1",
		map[string]any{"items": []map[string]any{{"material_type": "water_pump", "quantity": 1}}, "urgency_level": "bogus"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad urgency, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "urgency") {
		t.Fatalf("expected urgency error, got %s", rec.Body.String())
	}
}

func TestAPIHealthz(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	h := NewRouter(a)
	rec := do(t, h, "GET", "/healthz", "", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}
