package karma

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildQuery(t *testing.T) {
	if got := BuildQuery("  Boards of   Canada ", "  Music Has the Right to Children "); got != "Boards of Canada Music Has the Right to Children" {
		t.Fatalf("BuildQuery = %q", got)
	}
	if got := BuildQuery("   ", ""); got != "" {
		t.Fatalf("BuildQuery empty = %q", got)
	}
}

func TestClient(t *testing.T) {
	var lastAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/status":
			w.Write([]byte(`{"version":"0.1.0","username":"alice","connection":{"state":"connected"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/searches":
			var body struct {
				Query string `json:"query"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.Query == "offline" {
				w.WriteHeader(http.StatusServiceUnavailable)
				w.Write([]byte(`{"error":"not connected to Soulseek"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(Search{ID: 42, Query: body.Query})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/wishes":
			var body struct {
				Query    string `json:"query"`
				Lossless bool   `json:"lossless"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.Query == "dup" {
				w.WriteHeader(http.StatusConflict)
				w.Write([]byte(`{"error":"that's on the wishlist already"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(Wish{ID: 7, Query: body.Query, Lossless: body.Lossless})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/wishes":
			json.NewEncoder(w).Encode([]Wish{{ID: 7, Query: "dup", Lossless: true}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New(srv.URL+"/", "secret-token")
	ctx := context.Background()

	st, err := c.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if lastAuth != "Bearer secret-token" || st.Username != "alice" || st.Connection.State != "connected" {
		t.Fatalf("status = %+v, auth = %q", st, lastAuth)
	}

	s, err := c.Search(ctx, "Insomnium Anno 1696")
	if err != nil || s.ID != 42 || s.Query != "Insomnium Anno 1696" {
		t.Fatalf("search = %+v, err = %v", s, err)
	}

	if _, err := c.Search(ctx, "offline"); err == nil || !strings.Contains(err.Error(), "not connected to Soulseek") {
		t.Fatalf("expected error, got %v", err)
	}

	w, err := c.AddWish(ctx, "Insomnium Anno 1696", true)
	if err != nil || w.ID != 7 || !w.Lossless {
		t.Fatalf("add wish = %+v, err = %v", w, err)
	}

	if _, err := c.AddWish(ctx, "dup", false); !errors.Is(err, ErrAlreadyWished) {
		t.Fatalf("expected ErrAlreadyWished, got %v", err)
	}

	ws, err := c.Wishes(ctx)
	if err != nil || len(ws) != 1 || ws[0].ID != 7 {
		t.Fatalf("wishes = %+v, err = %v", ws, err)
	}
}
