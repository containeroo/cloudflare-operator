// Package cloudflarefake provides the isolated DNS API used by controller and Kind tests.
package cloudflarefake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
)

const (
	ZoneID   = "fixture-zone"
	ZoneName = "containeroo-test.org"
)

func New() http.Handler {
	var mu sync.Mutex
	nextID := 0
	records := make(map[string]map[string]any)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /zones", func(w http.ResponseWriter, r *http.Request) {
		zones := []map[string]string{}
		if name := r.URL.Query().Get("name"); name == "" || name == ZoneName {
			zones = append(zones, map[string]string{"name": ZoneName, "id": ZoneID})
		}
		list(w, r, zones)
	})
	const endpoint = "/zones/" + ZoneID + "/dns_records"
	mux.HandleFunc("GET "+endpoint, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		found := []map[string]any{}
		q := r.URL.Query()
		for _, record := range records {
			if name := q.Get("name.exact"); name != "" && record["name"] != name {
				continue
			}
			if kind := q.Get("type"); kind != "" && record["type"] != kind {
				continue
			}
			if comment := q.Get("comment.exact"); comment != "" && record["comment"] != comment {
				continue
			}
			found = append(found, record)
		}
		list(w, r, found)
	})
	mux.HandleFunc("POST "+endpoint, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var record map[string]any
		if err := json.NewDecoder(r.Body).Decode(&record); err != nil || record == nil {
			http.Error(w, "invalid record", http.StatusBadRequest)
			return
		}
		nextID++
		id := fmt.Sprintf("record-%d", nextID)
		record["id"] = id
		records[id] = record
		respond(w, record, nil)
	})
	mux.HandleFunc(endpoint+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		id := r.PathValue("id")
		record, ok := records[id]
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":81044,"message":"Record does not exist."}]}`))
			return
		}
		switch r.Method {
		case http.MethodGet:
		case http.MethodPatch:
			if err := json.NewDecoder(r.Body).Decode(&record); err != nil {
				http.Error(w, "invalid record", http.StatusBadRequest)
				return
			}
		case http.MethodDelete:
			delete(records, id)
		default:
			http.Error(w, "unsupported method", http.StatusMethodNotAllowed)
			return
		}
		respond(w, record, nil)
	})
	return mux
}

func list[T any](w http.ResponseWriter, r *http.Request, items []T) {
	if page := r.URL.Query().Get("page"); page != "" && page != "1" {
		items = []T{}
	}
	respond(w, items, map[string]int{"page": 1, "total_pages": 1, "count": len(items), "total_count": len(items)})
}

func respond(w http.ResponseWriter, result any, page map[string]int) {
	w.Header().Set("Content-Type", "application/json")
	reply := map[string]any{"success": true, "result": result}
	if page != nil {
		reply["result_info"] = page
	}
	_ = json.NewEncoder(w).Encode(reply)
}
