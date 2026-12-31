package handler

import (
	"net/http/httptest"
	"testing"
)

func TestRequestEntityQueryHeaderAndConflict(t *testing.T) {
	cases := []struct {
		name, url, header, want string
		ok                      bool
	}{
		{"query only", "/x?legal_entity_id=e1", "", "e1", true},
		{"header only", "/x", "e2", "e2", true},
		{"both equal", "/x?legal_entity_id=e1", "e1", "e1", true},
		{"both differ is ambiguous", "/x?legal_entity_id=e1", "e2", "", false},
		{"neither", "/x", "", "", true},
		{"spaces trimmed", "/x?legal_entity_id=%20e1%20", " e1 ", "e1", true},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", c.url, nil)
		if c.header != "" {
			r.Header.Set("X-Legal-Entity-Id", c.header)
		}
		got, ok := requestEntity(r)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: got (%q,%v), want (%q,%v)", c.name, got, ok, c.want, c.ok)
		}
	}
}
