package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestArchiveSttService(t *testing.T) {
	ctx := context.Background()
	lists := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/cus":
			lists++
			w.Write([]byte(`[{"uid":"Unit0001","language":"he"},{"uid":"Unit0001","language":"ru"},{"uid":"Unit0002","language":"he"}]`))
		case r.URL.Path == "/cus/Unit0001/content" && r.URL.Query().Get("lang") == "he":
			w.Write([]byte("שלום עולם\n\nפסקה שנייה"))
		case r.URL.Path == "/cus/Unit0002/content":
			w.Write(make([]byte, ARCHIVE_STT_MAX_BODY+1))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := NewArchiveSttService(srv.URL)

	units, err := s.ContentUnits(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]bool{"Unit0001": {"he": true, "ru": true}, "Unit0002": {"he": true}}
	if !reflect.DeepEqual(units, want) {
		t.Fatalf("got %v want %v", units, want)
	}

	if _, err := s.ContentUnits(ctx); err != nil || lists != 1 {
		t.Fatalf("the list should be kept: %d requests, %v", lists, err)
	}

	text, err := s.Content(ctx, "Unit0001", "he")
	if err != nil || text != "שלום עולם\n\nפסקה שנייה" {
		t.Fatalf("got %q, %v", text, err)
	}
	if _, err := s.Content(ctx, "Unit0001", "en"); err == nil {
		t.Fatal("404 should be an error")
	}
	if _, err := s.Content(ctx, "Unit0002", "he"); err == nil {
		t.Fatal("a too large response should be an error")
	}
}
