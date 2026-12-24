// Copyright (c) 2026 The VeChainThor developers

// Distributed under the GNU Lesser General Public License v3.0 software license, see the accompanying
// file LICENSE or <https://www.gnu.org/licenses/lgpl-3.0.html>

package admin_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vechain/thor/v2/api/admin"
	healthAPI "github.com/vechain/thor/v2/api/admin/health"
	"github.com/vechain/thor/v2/api/dto"
	apinode "github.com/vechain/thor/v2/api/node"
	"github.com/vechain/thor/v2/cmd/thor/node"
	"github.com/vechain/thor/v2/comm"
	"github.com/vechain/thor/v2/test/testchain"
	"github.com/vechain/thor/v2/thor"
	"github.com/vechain/thor/v2/txpool"
)

// TestAdminToggleAffectsNodeAPI is the e2e contract test: flipping
// /admin/features/txpool-api via the admin server must immediately gate
// /node/txpool on the business API server, via the shared atomic.Bool.
func TestAdminToggleAffectsNodeAPI(t *testing.T) {
	chain, err := testchain.NewDefault()
	require.NoError(t, err)
	pool := txpool.New(chain.Repo(), chain.Stater(), txpool.Options{
		Limit: 100, LimitPerAccount: 16, MaxLifetime: time.Minute,
	}, &thor.NoFork)
	defer pool.Close()

	enableTxPool := &atomic.Bool{}
	enableTxPool.Store(true)
	txpoolGate := admin.NewGate("txpool-api", enableTxPool)
	apiLogsGate := admin.NewGate("apilogs", &atomic.Bool{})
	pprofGate := admin.NewGate("pprof", &atomic.Bool{})

	// Admin server
	privKey, _ := crypto.HexToECDSA("99f0500549792796c14fed62011a51081dc5b5e68fe8bd8a13b86be829c4fd36")
	master := &node.Master{PrivateKey: privKey}
	adminHandler := admin.NewHTTPHandler(
		&slog.LevelVar{},
		healthAPI.New(chain.Repo(), comm.New(chain.Repo(), pool)),
		apiLogsGate, txpoolGate, pprofGate,
		master,
	)
	adminTS := httptest.NewServer(adminHandler)
	defer adminTS.Close()

	// Business API server, sharing enableTxPool with the admin gate
	nodeRouter := mux.NewRouter()
	apinode.New(comm.New(chain.Repo(), pool), pool, enableTxPool).Mount(nodeRouter, "/node")
	nodeTS := httptest.NewServer(nodeRouter)
	defer nodeTS.Close()

	// Sanity: initially enabled
	require.Equal(t, http.StatusOK, getStatus(t, nodeTS.URL+"/node/txpool"))

	// Toggle off via admin
	body, _ := json.Marshal(dto.ToggleStatus{Enabled: false})
	resp, err := http.Post(adminTS.URL+"/admin/features/txpool-api", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// Business endpoint now 503
	assert.Equal(t, http.StatusServiceUnavailable, getStatus(t, nodeTS.URL+"/node/txpool"))

	// Toggle back on via admin
	body, _ = json.Marshal(dto.ToggleStatus{Enabled: true})
	resp, err = http.Post(adminTS.URL+"/admin/features/txpool-api", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	assert.Equal(t, http.StatusOK, getStatus(t, nodeTS.URL+"/node/txpool"))
}

func TestAdminRequiresJSONContentType(t *testing.T) {
	apiLogs := &atomic.Bool{}
	txpoolOn := &atomic.Bool{}
	txpoolOn.Store(true)
	logLevel := &slog.LevelVar{}

	h := admin.NewHTTPHandler(
		logLevel,
		nil,
		admin.NewGate("apilogs", apiLogs),
		admin.NewGate("txpool-api", txpoolOn),
		admin.NewGate("pprof", &atomic.Bool{}),
		nil,
	)
	ts := httptest.NewServer(h)
	defer ts.Close()

	post := func(path, contentType, body string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}

	t.Run("features", func(t *testing.T) {
		const path = "/admin/features/txpool-api"
		const off = `{"enabled":false}`

		assert.Equal(t, http.StatusUnsupportedMediaType, post(path, "text/plain", off))
		assert.Equal(t, http.StatusUnsupportedMediaType, post(path, "", off))
		assert.True(t, txpoolOn.Load(), "gate must not change on rejected request")

		assert.Equal(t, http.StatusOK, post(path, "application/json", off))
		assert.False(t, txpoolOn.Load())

		assert.Equal(t, http.StatusOK, post(path, "application/json; charset=utf-8", `{"enabled":true}`))
		assert.True(t, txpoolOn.Load())
	})

	t.Run("features GET unaffected", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, getStatus(t, ts.URL+"/admin/features"))
	})

	t.Run("legacy apilogs", func(t *testing.T) {
		assert.Equal(t, http.StatusUnsupportedMediaType, post("/admin/apilogs", "text/plain", `{"enabled":true}`))
		assert.False(t, apiLogs.Load())
	})

	t.Run("loglevel", func(t *testing.T) {
		assert.Equal(t, http.StatusUnsupportedMediaType, post("/admin/loglevel", "text/plain", `{"level":"debug"}`))
		assert.NotEqual(t, slog.LevelDebug, logLevel.Level())

		assert.Equal(t, http.StatusOK, post("/admin/loglevel", "application/json", `{"level":"debug"}`))
	})
}

func getStatus(t *testing.T, url string) int {
	t.Helper()
	res, err := http.Get(url) //#nosec G107
	require.NoError(t, err)
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode
}
