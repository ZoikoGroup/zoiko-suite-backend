package domain

import "testing"

func TestAggregateRowVersion(t *testing.T) {
	o := &Obligation{ObligationID: "o1", RowVersion: 4}
	d := &Dispute{ObligationID: "o1", RowVersion: 2}
	emb := struct {
		*Dispute
		X int
	}{d, 1}
	cases := []struct {
		name string
		v    any
		id   string
		want int64
	}{
		{"obligation", o, "o1", 4},
		{"dispute", d, "o1", 2},
		{"embedded dispute payload", emb, "o1", 2},
		{"due sweep payload", map[string]any{"obligation": o}, "o1", 4},
		{"other aggregate", o, "o2", 0},
		{"no version", &Obligation{ObligationID: "o1"}, "o1", 0},
		{"unversioned payload", map[string]any{"x": 1}, "o1", 0},
		{"nil", nil, "o1", 0},
	}
	for _, c := range cases {
		got := AggregateRowVersion(c.v, c.id)
		if (got == nil) != (c.want == 0) || (got != nil && *got != c.want) {
			t.Errorf("%s: got %v want %d", c.name, got, c.want)
		}
	}
}
