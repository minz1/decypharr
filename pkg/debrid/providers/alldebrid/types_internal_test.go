package alldebrid

import (
	"encoding/json"
	"testing"
)

func TestMagnetsUnmarshalJSON(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		input string
		want  []int
	}{
		"array":         {input: `[{"id":1},{"id":2}]`, want: []int{1, 2}},
		"map":           {input: `{"first":{"id":1}}`, want: []int{1}},
		"single object": {input: `{"id":1,"filename":"Release.mkv"}`, want: []int{1}},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var magnets Magnets
			if err := json.Unmarshal([]byte(tt.input), &magnets); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			if len(magnets) != len(tt.want) {
				t.Fatalf("Unmarshal() returned %d magnets, want %d", len(magnets), len(tt.want))
			}
			for i, want := range tt.want {
				if magnets[i].ID != want {
					t.Errorf("magnets[%d].ID = %d, want %d", i, magnets[i].ID, want)
				}
			}
		})
	}
}
