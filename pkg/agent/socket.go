package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	k8s "github.com/chalkos-dev/chalkos-k8s/pkg/kubernetes"
	knode "github.com/chalkos-dev/chalkos-k8s/pkg/kubernetes/node"
	"github.com/chalkos-dev/chalkos-k8s/pkg/rollout"
)

// Socket is where the agent answers the flavor's hooks, which ask it what only it knows.
const Socket = "/run/k8s/agent.sock"

// Busy says why a delivery should wait, or "" when none needs to: while the join adds the node's
// etcd member and promotes it, a delivery that restarts the agent would leave a learner behind.
// A join that waits for the cluster keeps no delivery waiting: one may be what it waits for.
func (a *Agent) Busy() string {
	k := a.k
	if m, _, err := k.state.ReadMembership(); err != nil || m != knode.MembershipJoining {
		return ""
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.joining && !k.joinWaiting {
		return "the node is joining the cluster's etcd: " + k.joinStep
	}
	return ""
}

// busyAnswer is what GET /busy answers.
type busyAnswer struct {
	Busy string `json:"busy"`
}

// HealthAnswer is what GET /health answers: whether the agent decided the node's health, and why
// a node it decided is not healthy, empty when it is.
type HealthAnswer struct {
	Decided bool   `json:"decided"`
	Problem string `json:"problem,omitempty"`
}

// BootstrapAnswer is what POST /bootstrap answers: how many objects the control plane applied,
// whether the node was bootstrapped already, and the ID of the etcd cluster it is a member of.
type BootstrapAnswer struct {
	Applied   int    `json:"applied"`
	Already   bool   `json:"already"`
	ClusterID string `json:"clusterId"`
}

// errorAnswer is what an endpoint answers that failed: the error, and the reason of a refusal.
type errorAnswer struct {
	Error  string `json:"error"`
	Reason string `json:"reason,omitempty"`
}

// StatusAnswer is what GET /status answers: the node's Kubernetes status and, on a control plane
// that is or becomes an etcd member, its part in etcd as its member says, or why it could not be
// asked.
type StatusAnswer struct {
	Status
	Etcd      *EtcdFact `json:"etcd,omitempty"`
	EtcdError string    `json:"etcdError,omitempty"`
	// Retired are the names a bootstrapped control plane's admission policy refuses, and
	// RetiredError why they could not be read.
	Retired      *RetiredNames `json:"retired,omitempty"`
	RetiredError string        `json:"retiredError,omitempty"`
	// WrongSources are the other members' addresses that a control plane reaches from an
	// address its certificates do not name, which etcd refuses.
	WrongSources []WrongSource `json:"wrongSources,omitempty"`
}

// RetireRequest is what POST /retire takes: the name to retire.
type RetireRequest struct {
	Node string `json:"node"`
}

// Reencrypted is what POST /reencrypt answers: how many objects it rewrote, and how many etcd
// holds by key after.
type Reencrypted struct {
	Rewritten uint64    `json:"rewritten"`
	Encrypted Encrypted `json:"encrypted"`
}

// LeaveRequest is what POST /etcd/leave takes, as EtcdLeave does.
type LeaveRequest struct {
	ThroughOthers bool   `json:"throughOthers"`
	Leader        string `json:"leader"`
}

// RemoveMemberRequest is what POST /etcd/remove-member takes, as EtcdRemoveMember does.
type RemoveMemberRequest struct {
	Member       string `json:"member"`
	IgnoreQuorum bool   `json:"ignoreQuorum"`
	Leader       string `json:"leader"`
}

// Report is the node's Kubernetes status now, with its part in etcd on a control plane that is
// or becomes a member, and the other members it reaches from an address etcd refuses.
func (a *Agent) Report(ctx context.Context) (StatusAnswer, error) {
	k := a.k
	st, err := k.status(ctx)
	if err != nil {
		return StatusAnswer{}, err
	}
	s := StatusAnswer{Status: *st}
	if st.Kind == k8s.KindControlPlane && (st.Phase == PhaseBootstrapped || st.Phase == PhaseJoining) {
		e, members, err := k.etcdMembers(ctx)
		if err != nil {
			s.EtcdError = err.Error()
		} else {
			s.Etcd = &e
		}
		s.WrongSources = k.wrongSources(members, st.Phase == PhaseJoining)
	}
	if st.Kind == k8s.KindControlPlane && st.Phase == PhaseBootstrapped {
		if r, err := k.retiredNames(ctx); err != nil {
			s.RetiredError = err.Error()
		} else {
			s.Retired = &r
		}
	}
	return s, nil
}

// bootstrap bootstraps the node, or tells it is a member already, and gives its cluster's ID.
func (a *Agent) bootstrap(ctx context.Context) (BootstrapAnswer, error) {
	applied, err := a.Bootstrap(ctx)
	var b BootstrapAnswer
	switch {
	case errors.Is(err, ErrBootstrappedAlready):
		b.Already = true
	case err != nil:
		return BootstrapAnswer{}, err
	}
	b.Applied = applied
	e, err := a.k.etcdFact(ctx)
	if err != nil {
		return BootstrapAnswer{}, fmt.Errorf("the bootstrapped node's etcd: %w", err)
	}
	b.ClusterID = e.ClusterID
	return b, nil
}

// Serve answers the hooks on the Unix socket path until ctx ends: GET /busy, why a delivery should
// wait; GET /facts, the node's facts; GET /health, the node's health; GET /status, its status;
// GET /etcd/members, its etcd cluster's members; GET /etcd/state, their health and leader;
// GET /api-servers, the API servers and Nodes; POST /bootstrap, the bootstrap of the node;
// POST /etcd/leave, its leave of etcd; POST /etcd/remove-member, the removal of another member;
// POST /etcd/move-leader, a hand-off of etcd's leadership; POST /etcd/restart/reserve and
// POST /etcd/restart/release, etcd's restart reservation for a reboot; GET /etcd/restart and
// POST /etcd/restart/unlock, that reservation as an operator reads and deletes it; POST /drain and POST /uncordon, a
// Node's drain and uncordon; POST /retire, the Kubernetes part of a retired name;
// POST /restart-addons, GET /token-secrets, GET /encrypted, POST /reencrypt and
// POST /renew-kubelet-serving, the steps of rotations, and GET /pods-trust-ca and GET /tokens,
// what their finishes wait for; GET /tokens after the switch its query's switched gives, in
// RFC 3339.
// The socket is readable by root alone, as the hooks run.
func (a *Agent) Serve(ctx context.Context, path string) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /busy", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, busyAnswer{Busy: a.Busy()}, nil)
	})
	mux.HandleFunc("GET /facts", func(w http.ResponseWriter, r *http.Request) {
		f, err := a.Facts(r.Context())
		answer(w, f, err)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		decided, err := a.Health(r.Context())
		h := HealthAnswer{Decided: decided}
		if err != nil {
			h.Problem = err.Error()
		}
		answer(w, h, nil)
	})
	mux.HandleFunc("POST /bootstrap", func(w http.ResponseWriter, r *http.Request) {
		b, err := a.bootstrap(r.Context())
		answer(w, b, err)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		s, err := a.Report(r.Context())
		answer(w, s, err)
	})
	mux.HandleFunc("GET /etcd/state", func(w http.ResponseWriter, r *http.Request) {
		st, err := a.EtcdState(r.Context())
		answer(w, st, err)
	})
	mux.HandleFunc("POST /daemonsets-ready", func(w http.ResponseWriter, r *http.Request) {
		var check DaemonSetCheck
		if err := json.NewDecoder(r.Body).Decode(&check); err != nil {
			answer(w, nil, err)
			return
		}
		cs, _, err := a.k.apiClient(a.k.etcdMember)
		if err != nil {
			answer(w, nil, err)
			return
		}
		ready, err := daemonSetsReady(r.Context(), cs, check)
		answer(w, ready, err)
	})
	mux.HandleFunc("GET /api-servers", func(w http.ResponseWriter, r *http.Request) {
		f, err := a.APIServers(r.Context())
		answer(w, f, err)
	})
	mux.HandleFunc("POST /etcd/move-leader", func(w http.ResponseWriter, r *http.Request) {
		var req rollout.MoveLeaderArgs
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			answer(w, nil, err)
			return
		}
		leader, err := a.MoveLeader(r.Context(), req.Away, req.Leader)
		answer(w, rollout.Moved{Leader: leader}, err)
	})
	mux.HandleFunc("POST /etcd/restart/reserve", func(w http.ResponseWriter, r *http.Request) {
		var req RestartArgs
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			answer(w, nil, err)
			return
		}
		res, err := a.ReserveRestart(r.Context(), req.Node)
		answer(w, res, err)
	})
	mux.HandleFunc("POST /etcd/restart/release", func(w http.ResponseWriter, r *http.Request) {
		var req RestartArgs
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			answer(w, nil, err)
			return
		}
		released, err := a.ReleaseRestart(r.Context(), req.Node)
		answer(w, RestartReleased{Released: released}, err)
	})
	mux.HandleFunc("GET /etcd/restart", func(w http.ResponseWriter, r *http.Request) {
		l, err := a.RestartLock(r.Context())
		answer(w, l, err)
	})
	mux.HandleFunc("POST /etcd/restart/unlock", func(w http.ResponseWriter, r *http.Request) {
		var req RestartUnlockArgs
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			answer(w, nil, err)
			return
		}
		res, err := a.RestartUnlock(r.Context(), req)
		answer(w, res, err)
	})
	mux.HandleFunc("POST /retire", func(w http.ResponseWriter, r *http.Request) {
		var req RetireRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			answer(w, nil, err)
			return
		}
		ret, err := a.Retire(r.Context(), req.Node)
		answer(w, ret, err)
	})
	mux.HandleFunc("POST /restart-addons", func(w http.ResponseWriter, r *http.Request) {
		res, err := a.RestartAddons(r.Context())
		answer(w, res, err)
	})
	mux.HandleFunc("GET /token-secrets", func(w http.ResponseWriter, r *http.Request) {
		names, err := a.TokenSecrets(r.Context())
		answer(w, names, err)
	})
	mux.HandleFunc("GET /pods-trust-ca", func(w http.ResponseWriter, r *http.Request) {
		p, err := a.PodsTrustCA(r.Context())
		answer(w, p, err)
	})
	mux.HandleFunc("GET /tokens", func(w http.ResponseWriter, r *http.Request) {
		switched, err := time.Parse(time.RFC3339, r.URL.Query().Get("switched"))
		if err != nil {
			answer(w, nil, fmt.Errorf("switched: %w", err))
			return
		}
		t, err := a.Tokens(r.Context(), switched, time.Now())
		answer(w, t, err)
	})
	mux.HandleFunc("GET /encrypted", func(w http.ResponseWriter, r *http.Request) {
		e, err := a.Encrypted(r.Context())
		answer(w, e, err)
	})
	mux.HandleFunc("POST /reencrypt", func(w http.ResponseWriter, r *http.Request) {
		rewritten, e, err := a.Reencrypt(r.Context())
		answer(w, Reencrypted{Rewritten: rewritten, Encrypted: e}, err)
	})
	mux.HandleFunc("POST /renew-kubelet-serving", func(w http.ResponseWriter, r *http.Request) {
		answer(w, struct{}{}, a.RenewKubeletServing(r.Context()))
	})
	mux.HandleFunc("POST /drain", func(w http.ResponseWriter, r *http.Request) {
		var req rollout.DrainArgs
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			answer(w, nil, err)
			return
		}
		d, err := a.Drain(r.Context(), req)
		answer(w, d, err)
	})
	mux.HandleFunc("POST /uncordon", func(w http.ResponseWriter, r *http.Request) {
		var req rollout.NodeArgs
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			answer(w, nil, err)
			return
		}
		uncordoned, err := a.Uncordon(r.Context(), req.Node)
		answer(w, rollout.Uncordoned{Uncordoned: uncordoned}, err)
	})
	mux.HandleFunc("GET /etcd/members", func(w http.ResponseWriter, r *http.Request) {
		m, err := a.EtcdMembers(r.Context())
		answer(w, m, err)
	})
	mux.HandleFunc("POST /etcd/leave", func(w http.ResponseWriter, r *http.Request) {
		var req LeaveRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			answer(w, nil, err)
			return
		}
		answer(w, struct{}{}, a.EtcdLeave(r.Context(), req.ThroughOthers, req.Leader))
	})
	mux.HandleFunc("POST /etcd/remove-member", func(w http.ResponseWriter, r *http.Request) {
		var req RemoveMemberRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			answer(w, nil, err)
			return
		}
		m, err := a.EtcdRemoveMember(r.Context(), req.Member, req.IgnoreQuorum, req.Leader)
		answer(w, m, err)
	})
	return serve(ctx, path, mux)
}

// VIPSocket is where chalkos-k8s vip answers the hook vip-release.
const VIPSocket = "/run/k8s/vip.sock"

// ServeVIP answers on the Unix socket path until ctx ends, as chalkos-k8s vip does: POST
// /vip/release, which makes the node stand down from the VIP election. The socket is readable by
// root alone, as the hooks run.
func (a *Agent) ServeVIP(ctx context.Context, path string) error {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /vip/release", func(w http.ResponseWriter, r *http.Request) {
		rel, err := a.ReleaseVIP(r.Context())
		answer(w, rel, err)
	})
	return serve(ctx, path, mux)
}

// serve answers with mux on the Unix socket path, readable by root alone, until ctx ends.
func serve(ctx context.Context, path string, mux *http.ServeMux) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// answer writes v as JSON, a refusal with status 409, or another err with status 500.
func answer(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if r, ok := errors.AsType[*Refusal](err); ok {
		w.WriteHeader(http.StatusConflict)
		v = errorAnswer{Error: r.Message, Reason: r.Reason}
	} else if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		v = errorAnswer{Error: err.Error()}
	}
	_ = json.NewEncoder(w).Encode(v)
}

// Ask calls the agent at the socket path with the method on the endpoint, such as GET /facts,
// with in as the request's JSON body unless it is nil, and decodes its answer into out. An
// endpoint that failed is an error with the agent's words, a *Refusal when the agent refused.
func Ask(ctx context.Context, path, method, endpoint string, in, out any) error {
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://agent"+endpoint, body)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e errorAnswer
		switch err := json.NewDecoder(resp.Body).Decode(&e); {
		case err != nil || e.Error == "":
			return fmt.Errorf("the agent answers %s", resp.Status)
		case e.Reason != "":
			return &Refusal{Reason: e.Reason, Message: e.Error}
		}
		return errors.New(e.Error)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// AskBusy asks the agent at the socket path why a delivery should wait; "" when nothing keeps it
// waiting.
func AskBusy(ctx context.Context, path string) (string, error) {
	var b busyAnswer
	err := Ask(ctx, path, http.MethodGet, "/busy", nil, &b)
	return b.Busy, err
}
