package wiki

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
)

func TestVisitTimeseriesBoundsPendingResponses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, err := NewClient(t.TempDir(), "fixture", 1)
		if err != nil {
			t.Fatal(err)
		}
		requests, visits := 0, 0
		c.httpClient.Transport = responseTransport(func() *http.Response {
			requests++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[]}`))}
		})
		ids := []int{1, 2, 3, 4}
		err = c.VisitTimeseries(t.Context(), ids, []string{"5m"}, func(id int, r TimeseriesResult) {
			visits++
			if visits == 1 {
				// While the first response is being consumed, the only worker
				// can finish its next fetch but must wait to hand it over.
				synctest.Wait()
				if requests > 2 {
					t.Errorf("fetched %d histories before first visit returned", requests)
				}
			}
		})
		if err != nil || visits != len(ids) {
			t.Fatalf("visited %d histories, want %d: %v", visits, len(ids), err)
		}
	})
}
