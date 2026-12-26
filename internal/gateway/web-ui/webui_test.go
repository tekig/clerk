package webui

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tekig/clerk/internal/pb"
	"github.com/tekig/clerk/internal/repository/mem"
	"github.com/tekig/clerk/internal/searcher"
	"github.com/tekig/clerk/internal/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestWebUI_Search(t *testing.T) {
	cache := mem.NewCache()
	s, err := searcher.NewSearcher(mem.NewStorage(), cache)
	if err != nil {
		t.Fatalf("new searcher: %v", err)
	}
	t.Cleanup(func() {
		s.Close()
	})

	id := uuid.New()
	event := &pb.Event{
		Id: id[:],
		Attributes: []*pb.Attribute{
			{Key: "string", Value: &pb.Attribute_AsString{AsString: "value"}},
			{Key: "int", Value: &pb.Attribute_AsInt64{AsInt64: 7}},
			{Key: "nan", Value: &pb.Attribute_AsDouble{AsDouble: math.NaN()}},
			{Key: "bool", Value: &pb.Attribute_AsBool{AsBool: true}},
		},
	}
	cache.Set(context.Background(), event)

	g, err := NewWebUI(SearcherConfig{Searcher: s})
	if err != nil {
		t.Fatalf("new web ui: %v", err)
	}

	unknown := uuid.New().String()
	const html, json = "text/html", "application/json"

	for _, tt := range []struct {
		name        string
		path        string
		code        int
		contentType string
		body        string
	}{
		{"html by default", "/event/" + id.String(), http.StatusOK, html, "<table"},
		{"html", "/event/" + id.String() + "?format=html", http.StatusOK, html, "<table"},
		{"unknown format", "/event/" + id.String() + "?format=xml", http.StatusBadRequest, html, "unknown format"},
		{"bad id", "/event/abc", http.StatusBadRequest, html, "bad request"},
		{"bad id pjson", "/event/abc?format=pjson", http.StatusBadRequest, json, `"error":"bad request`},
		{"not found", "/event/" + unknown, http.StatusNotFound, html, "event not found"},
		{"not found pjson", "/event/" + unknown + "?format=pjson", http.StatusNotFound, json, `{"error":"event not found"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			g.server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.path, nil))

			body, err := io.ReadAll(rec.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if rec.Code != tt.code {
				t.Errorf("code = %d, want %d", rec.Code, tt.code)
			}
			if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, tt.contentType) {
				t.Errorf("content type = %q, want %q", got, tt.contentType)
			}
			if !strings.Contains(string(body), tt.body) {
				t.Errorf("body = %s, want %s", body, tt.body)
			}
		})
	}

	// protojson does not guarantee stable output, so compare decoded messages
	t.Run("pjson", func(t *testing.T) {
		rec := httptest.NewRecorder()
		g.server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/event/"+id.String()+"?format=pjson", nil))

		if rec.Code != http.StatusOK {
			t.Errorf("code = %d, want %d", rec.Code, http.StatusOK)
		}
		got := &pb.Event{}
		if err := protojson.Unmarshal(rec.Body.Bytes(), got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !proto.Equal(got, event) {
			t.Errorf("event = %v, want %v", got, event)
		}
	})
}
