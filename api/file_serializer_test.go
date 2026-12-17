package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	mdbmodels "github.com/Bnei-Baruch/archive-backend/mdb/models"
)

func TestMdbToFileUpdatedAt(t *testing.T) {
	loc := time.FixedZone("x", 2*3600)
	created := time.Date(2026, 12, 8, 11, 39, 0, 0, loc)

	cases := []struct {
		name string
		file mdbmodels.File
		want string // empty means field omitted
	}{
		{"created_at wins, in UTC, date only", mdbmodels.File{CreatedAt: created}, "2026-12-08"},
		{"UTC date used near midnight", mdbmodels.File{CreatedAt: time.Date(2026, 12, 9, 1, 0, 0, 0, loc)}, "2026-12-08"},
		{"no date omits field", mdbmodels.File{}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.file.UID = "abcdefgh"
			f, err := mdbToFile(&c.file)
			require.NoError(t, err)
			b, err := json.Marshal(f)
			require.NoError(t, err)
			var m map[string]interface{}
			require.NoError(t, json.Unmarshal(b, &m))
			if c.want == "" {
				require.NotContains(t, m, "updated_at")
			} else {
				require.Equal(t, c.want, m["updated_at"])
			}
			require.Contains(t, m, "id") // existing fields untouched
		})
	}
}
