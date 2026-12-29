package torbox

import (
	"encoding/json"
	"testing"
)

func TestAddMagnetResponseUnmarshalJSON(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		input string
		want  int
	}{
		"object": {input: `{"success":true,"data":{"torrent_id":11,"hash":"abc"}}`, want: 1},
		"array":  {input: `{"success":true,"data":[{"id":11},{"id":12}]}`, want: 2},
		"null":   {input: `{"success":false,"data":null}`, want: 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var got AddMagnetResponse
			if err := json.Unmarshal([]byte(tc.input), &got); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			if len(got.Data) != tc.want {
				t.Fatalf("len(Data) = %d, want %d", len(got.Data), tc.want)
			}
		})
	}
}

func TestInfoResponseUnmarshalJSON(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		input  string
		wantID int
		wantOK bool
	}{
		"object": {input: `{"success":true,"data":{"id":7,"name":"show"}}`, wantID: 7, wantOK: true},
		"array":  {input: `{"success":true,"data":[{"id":8,"name":"movie"}]}`, wantID: 8, wantOK: true},
		"empty":  {input: `{"success":true,"data":[]}`, wantOK: false},
		"null":   {input: `{"success":false,"data":null}`, wantOK: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var got InfoResponse
			if err := json.Unmarshal([]byte(tc.input), &got); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			if (got.Data != nil) != tc.wantOK {
				t.Fatalf("Data != nil is %t, want %t", got.Data != nil, tc.wantOK)
			}
			if tc.wantOK && got.Data.ID != tc.wantID {
				t.Fatalf("Data.ID = %d, want %d", got.Data.ID, tc.wantID)
			}
		})
	}
}
