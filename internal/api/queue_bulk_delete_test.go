package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/kipsilabs/altmount/internal/database"
	"github.com/stretchr/testify/require"
)

// An item that is being processed must not keep the others from being deleted.
func TestHandleDeleteQueueBulk_SkipsProcessing(t *testing.T) {
	server, repo := newSABnzbdDeleteTestServer(t)
	dir := t.TempDir()
	var ids []int64
	var paths []string
	for i := range 11 {
		paths = append(paths, filepath.Join(dir, fmt.Sprintf("%d.nzb", i)))
		ids = append(ids, addFailedQueueItem(t, repo, paths[i]))
	}
	require.NoError(t, repo.UpdateQueueItemStatus(t.Context(), ids[4], database.QueueStatusProcessing, nil))

	app := fiber.New()
	app.Delete("/queue/bulk", server.handleDeleteQueueBulk)
	body, err := json.Marshal(map[string]any{"ids": append(ids, 9999)}) // 9999 does not exist
	require.NoError(t, err)
	req := httptest.NewRequest("DELETE", "/queue/bulk", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
	var got struct {
		Data struct {
			Deleted int `json:"deleted_count"`
			Skipped int `json:"skipped_count"`
		} `json:"data"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
	require.Equal(t, 10, got.Data.Deleted)
	require.Equal(t, 1, got.Data.Skipped)

	for i, id := range ids {
		item, err := repo.GetQueueItem(t.Context(), id)
		require.NoError(t, err)
		if i == 4 {
			require.NotNil(t, item)
			require.FileExists(t, paths[i])
		} else {
			require.Nil(t, item)
			require.NoFileExists(t, paths[i])
		}
	}
}
