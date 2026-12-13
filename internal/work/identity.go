package work

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/autobutler-org/factory/internal/db"
	"github.com/jackc/pgx/v5"
)

const (
	// CredentialPrefix starts every worker credential, so a bearer token can be
	// told apart from the shared API token, an API token, and a ServiceAccount
	// token.
	CredentialPrefix = "fwc_"
	// ModelProxyPrefix starts every per-sandbox model API proxy token (#81), so
	// the proxy can tell it apart from worker credentials and API tokens.
	ModelProxyPrefix = "fmp_"
)

// ErrAlreadyRegistered is a pod registering a second time. A pod registers
// once, so its token file is worth nothing once its worker has registered.
var ErrAlreadyRegistered = errors.New("this pod has already registered; a worker registers once per pod, so start a new sandbox")

// Pod is the sandbox pod a worker proved it runs in (sandbox.Identity).
type Pod struct {
	// Sandbox is the Job's name, which the worker registers under.
	Sandbox string
	// Key is the sandbox key the launcher gave the Job.
	Key string
	// Name is the pod's name.
	Name string
	// UID is the pod's uid.
	UID string
	// IP is the pod's cluster IP, as reported by its status.
	IP string
}

// PodRegistration is what RegisterPod returns for a newly bound pod: the
// worker row, its API credential (fwc_...), and its model API proxy token
// (fmp_...), each shown once and kept only as its SHA-256.
type PodRegistration struct {
	Worker          db.Worker
	Credential      string
	ModelProxyToken string
}

// WorkerPrincipal is the worker a credential belongs to, and the only chain
// it may claim from.
type WorkerPrincipal struct {
	ID         string
	SandboxKey string
}

// ModelProxyPrincipal is the worker a model proxy token belongs to while it
// holds a live lease on an agent session step (implement, review, fix).
type ModelProxyPrincipal struct {
	WorkerID   string
	SandboxKey string
	PodIP      string
}

// RegisterPod registers the worker of a sandbox pod and returns it with a
// new credential and model proxy token, each returned only here and stored
// only as its SHA-256. The name is the sandbox's and the kind is cluster,
// whatever in says; in supplies the capabilities and version. A pod that has
// registered before gets ErrAlreadyRegistered and its first credential stays
// valid; a new pod of the same sandbox replaces it.
func (s *Service) RegisterPod(ctx context.Context, in WorkerInput, pod Pod) (PodRegistration, error) {
	if pod.Sandbox == "" || pod.Key == "" || pod.UID == "" {
		return PodRegistration{}, fmt.Errorf("%w: a pod registration needs the sandbox, its key and the pod uid", ErrInvalid)
	}
	in.Name, in.Kind = pod.Sandbox, WorkerCluster
	params, err := in.params()
	if err != nil {
		return PodRegistration{}, err
	}
	credential := CredentialPrefix + rand.Text() + rand.Text()
	credHash := sha256.Sum256([]byte(credential))
	proxyToken := ModelProxyPrefix + rand.Text() + rand.Text()
	proxyHash := sha256.Sum256([]byte(proxyToken))
	var w db.Worker
	err = s.inTx(ctx, func(q *db.Queries) error {
		var err error
		if w, err = q.RegisterWorker(ctx, params); err != nil {
			return fmt.Errorf("register worker: %w", err)
		}
		_, err = q.BindWorkerCredential(ctx, db.BindWorkerCredentialParams{
			WorkerID: w.ID, PodUid: pod.UID, SandboxKey: pod.Key,
			CredentialHash: credHash[:], ModelProxyHash: proxyHash[:], PodName: pod.Name, PodIp: pod.IP,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("pod %s of %s: %w", pod.UID, pod.Sandbox, ErrAlreadyRegistered)
		}
		if err != nil {
			return fmt.Errorf("bind the worker to its pod: %w", err)
		}
		return nil
	})
	if err != nil {
		return PodRegistration{}, err
	}
	return PodRegistration{Worker: w, Credential: credential, ModelProxyToken: proxyToken}, nil
}

// WorkerByCredential returns the worker a credential belongs to, or
// ErrNotFound for a credential that is unknown, replaced by a newer pod's,
// or held by a worker marked gone.
func (s *Service) WorkerByCredential(ctx context.Context, credential string) (WorkerPrincipal, error) {
	hash := sha256.Sum256([]byte(credential))
	row, err := db.New(s.pool).WorkerByCredential(ctx, hash[:])
	if err != nil {
		return WorkerPrincipal{}, notFound(err, "worker credential")
	}
	return WorkerPrincipal{ID: row.WorkerID, SandboxKey: row.SandboxKey}, nil
}

// WorkerByModelProxyToken returns the worker a model proxy token belongs to,
// or ErrNotFound for a token that lacks ModelProxyPrefix, is unknown, was
// replaced by a newer pod's, belongs to a worker marked gone, or belongs to a
// worker that does not currently hold a live lease on an implement, review,
// or fix step.
func (s *Service) WorkerByModelProxyToken(ctx context.Context, token string) (ModelProxyPrincipal, error) {
	if !strings.HasPrefix(token, ModelProxyPrefix) {
		return ModelProxyPrincipal{}, fmt.Errorf("model proxy token: %w", ErrNotFound)
	}
	hash := sha256.Sum256([]byte(token))
	row, err := db.New(s.pool).WorkerByModelProxyToken(ctx, hash[:])
	if err != nil {
		return ModelProxyPrincipal{}, notFound(err, "model proxy token")
	}
	return ModelProxyPrincipal{WorkerID: row.WorkerID, SandboxKey: row.SandboxKey, PodIP: row.PodIp}, nil
}
