package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// An idle agent must end at once when it is told to, not at the next interval:
// SRC waits for it, and so do the install script and a shutdown of AIX.
func TestRunStopsWhenIdle(t *testing.T) {
	watching := make(chan struct{}, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") == "" {
			_, _ = w.Write([]byte(`{"kind":"NodeList","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[]}`))
			return
		}
		// The end of the initial list, for a client that asks for it in the watch.
		_, _ = w.Write([]byte(`{"type":"BOOKMARK","object":{"kind":"Node","apiVersion":"v1","metadata":{"resourceVersion":"1","annotations":{"k8s.io/initial-events-end":"true"}}}}` + "\n"))
		w.(http.Flusher).Flush()
		watching <- struct{}{}
		<-r.Context().Done()
	}))
	defer srv.Close()

	e := newEnv(t)
	e.a.Kube = kubernetes.NewForConfigOrDie(&rest.Config{Host: srv.URL})
	e.a.Info = nil
	e.a.NoPullSecret = true
	e.a.Interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- e.a.Run(ctx) }()
	select {
	case <-watching:
	case <-time.After(10 * time.Second):
		t.Fatal("the agent does not watch its node")
	}
	time.Sleep(200 * time.Millisecond) // let it go idle
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the agent does not stop")
	}
}
