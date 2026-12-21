package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestArchiveSTTClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cus/abc/markup":
			w.Write([]byte(`{"uid":"abc","language":"he","transcript":{"file_uid":"f1"},"paragraphs":[{"i":0,"start":1.5,"end":3,"speaker":"rav"}],"chapters":[{"type":"qa","start":0,"end":3,"p_start":0,"p_end":0}]}`))
		case "/cus/abc/find":
			if r.URL.Query().Get("q") != "שלום" || r.URL.Query().Get("lang") != "he" {
				t.Errorf("find query = %s", r.URL.RawQuery)
			}
			w.Write([]byte(`{"language":"he","results":[{"start":1,"end":2,"score":0.9,"source":"audio","p":0}]}`))
		case "/cus/broken/markup":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewArchiveSTT(server.URL+"/", time.Second)
	ctx := context.Background()

	markup, err := client.Markup(ctx, "abc")
	if err != nil || markup == nil || markup.Transcript.FileUID != "f1" || *markup.Paragraphs[0].Speaker != "rav" || markup.Chapters[0].Type != "qa" {
		t.Fatalf("markup = %+v, %v", markup, err)
	}
	if markup, err := client.Markup(ctx, "none"); markup != nil || err != nil {
		t.Fatalf("404: %+v, %v", markup, err)
	}
	if _, err := client.Markup(ctx, "broken"); err == nil {
		t.Fatal("500 is not an error")
	}
	found, err := client.Find(ctx, "abc", "he", "שלום", 5)
	if err != nil || len(found.Results) != 1 || *found.Results[0].P != 0 {
		t.Fatalf("find = %+v, %v", found, err)
	}
}
