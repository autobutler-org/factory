package sandbox

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

var testConfig = JobsConfig{
	Namespace:          "factory-workers",
	Image:              "ghcr.io/autobutler-org/factory-worker@sha256:abc",
	ServiceAccountName: "factory-worker",
	ServerURL:          "http://factory.factory.svc:8080",
	RuntimeClassName:   "gvisor",
	NodeSelector:       map[string]string{"factory.autobutler.org/workers": "true"},
	Tolerations: []corev1.Toleration{{
		Key: "factory.autobutler.org/workers", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule,
	}},
	Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("10Gi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi")},
	},
	ModelKeySecret: "factory-model-api-key",
}

func newTestJobs(t *testing.T, objects ...any) (*Jobs, *fake.Clientset) {
	t.Helper()
	client := fake.NewClientset()
	for _, o := range objects {
		var err error
		switch o := o.(type) {
		case *batchv1.Job:
			_, err = client.BatchV1().Jobs(o.Namespace).Create(t.Context(), o, metav1.CreateOptions{})
		case *corev1.Pod:
			_, err = client.CoreV1().Pods(o.Namespace).Create(t.Context(), o, metav1.CreateOptions{})
		default:
			t.Fatalf("unexpected object %T", o)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	j, err := NewJobs(client, &rest.Config{Host: "https://kube.example:6443"}, testConfig)
	if err != nil {
		t.Fatalf("NewJobs: %v", err)
	}
	return j, client
}

func TestNewJobsRequiresConfig(t *testing.T) {
	t.Parallel()
	client := fake.NewClientset()
	restConfig := &rest.Config{Host: "https://kube.example:6443"}
	tests := []struct {
		name string
		edit func(*JobsConfig)
		want string
	}{
		{"namespace", func(c *JobsConfig) { c.Namespace = "" }, "namespace"},
		{"image", func(c *JobsConfig) { c.Image = "" }, "image"},
		{"server URL", func(c *JobsConfig) { c.ServerURL = "" }, "server URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := testConfig
			tt.edit(&cfg)
			_, err := NewJobs(client, restConfig, cfg)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("NewJobs error = %v, want one naming %q", err, tt.want)
			}
		})
	}
}

func TestJobsEnsureCreatesWorkerJob(t *testing.T) {
	t.Parallel()
	j, client := newTestJobs(t)

	sb, err := j.Ensure(t.Context(), "worker-a1", "item-1/o/r", "")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if sb != (Sandbox{Name: "worker-a1", Key: "item-1/o/r", Image: testConfig.Image, Phase: PhasePending}) {
		t.Errorf("Ensure = %+v, want worker-a1 pending", sb)
	}

	job, err := client.BatchV1().Jobs("factory-workers").Get(t.Context(), "worker-a1", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Labels[labelManagedBy] != managedByValue {
		t.Errorf("job labels = %v, want %s=%s", job.Labels, labelManagedBy, managedByValue)
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Errorf("backoffLimit = %v, want 0: a failed worker is retried by re-claiming, not by the Job", job.Spec.BackoffLimit)
	}
	if job.Spec.TTLSecondsAfterFinished == nil {
		t.Error("ttlSecondsAfterFinished is unset, want finished Jobs cleaned up")
	}
	pod := job.Spec.Template.Spec
	if pod.TerminationGracePeriodSeconds == nil || *pod.TerminationGracePeriodSeconds < 30 {
		t.Errorf("terminationGracePeriodSeconds = %v, want time to release the step", pod.TerminationGracePeriodSeconds)
	}
	if pod.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("restartPolicy = %q, want Never", pod.RestartPolicy)
	}
	if pod.ServiceAccountName != "factory-worker" {
		t.Errorf("serviceAccountName = %q", pod.ServiceAccountName)
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("automountServiceAccountToken is not false: the worker must not hold a Kubernetes API token")
	}
	if pod.RuntimeClassName == nil || *pod.RuntimeClassName != "gvisor" {
		t.Errorf("runtimeClassName = %v, want gvisor", pod.RuntimeClassName)
	}
	if pod.ShareProcessNamespace != nil && *pod.ShareProcessNamespace {
		t.Error("shareProcessNamespace is true: worker and session must have separate PID namespaces")
	}
	if len(pod.InitContainers) != 1 {
		t.Fatalf("initContainers = %d, want 1 (session sidecar)", len(pod.InitContainers))
	}
	if len(pod.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(pod.Containers))
	}
	c := pod.Containers[0]
	if c.Name != workerContainer || c.Image != testConfig.Image {
		t.Errorf("container = %s %s", c.Name, c.Image)
	}
	if strings.Join(c.Args, " ") != "worker" {
		t.Errorf("args = %v, want [worker]", c.Args)
	}
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			env[e.Name] = "secret:" + e.ValueFrom.SecretKeyRef.Name + "/" + e.ValueFrom.SecretKeyRef.Key
		}
	}
	for k, want := range map[string]string{
		"FACTORY_URL":            testConfig.ServerURL,
		"FACTORY_SANDBOX":        "worker-a1",
		"FACTORY_SANDBOX_KEY":    "item-1/o/r",
		"FACTORY_WORK_DIR":       WorkspaceDir,
		"FACTORY_CLONE_DIR":      ClonesDir,
		"FACTORY_SESSION_SOCKET": SessionSocketPath,
		"FACTORY_HARNESSES":      "claude-code",
		"FACTORY_TOKEN_FILE":     tokenDir + "/" + tokenFile,
	} {
		if env[k] != want {
			t.Errorf("worker env %s = %q, want %q", k, env[k], want)
		}
	}
	// Worker holds neither the shared API token, FACTORY_CONTAINED, nor the direct model key.
	for _, forbidden := range []string{"FACTORY_API_TOKEN", "FACTORY_CONTAINED", "ANTHROPIC_API_KEY"} {
		if v, ok := env[forbidden]; ok {
			t.Errorf("worker env %s = %q, want it unset", forbidden, v)
		}
	}

	// Session native sidecar container.
	sess := pod.InitContainers[0]
	if sess.Name != sessionContainer || sess.Image != testConfig.Image {
		t.Errorf("session container = %s %s", sess.Name, sess.Image)
	}
	if sess.RestartPolicy == nil || *sess.RestartPolicy != corev1.ContainerRestartPolicyAlways {
		t.Errorf("session restartPolicy = %v, want Always (native sidecar)", sess.RestartPolicy)
	}
	if got := strings.Join(sess.Args, " "); got != "session-agent --socket "+SessionSocketPath {
		t.Errorf("session args = %q, want session-agent --socket %s", got, SessionSocketPath)
	}
	if sess.StartupProbe == nil || sess.StartupProbe.Exec == nil ||
		strings.Join(sess.StartupProbe.Exec.Command, " ") != "factory session-agent --ping --socket "+SessionSocketPath {
		t.Errorf("session startupProbe = %+v", sess.StartupProbe)
	}
	sessEnv := map[string]string{}
	for _, e := range sess.Env {
		sessEnv[e.Name] = e.Value
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			sessEnv[e.Name] = "secret:" + e.ValueFrom.SecretKeyRef.Name + "/" + e.ValueFrom.SecretKeyRef.Key
		}
		if strings.HasPrefix(e.Name, "FACTORY_") || e.Name == "PATH" {
			t.Errorf("session env must not set %s", e.Name)
		}
	}
	for k, want := range map[string]string{
		"HOME":              "/home/session",
		"USER":              "session",
		"ANTHROPIC_API_KEY": "secret:factory-model-api-key/api-key",
	} {
		if sessEnv[k] != want {
			t.Errorf("session env %s = %q, want %q", k, sessEnv[k], want)
		}
	}

	if job.Annotations[annotationKey] != "item-1/o/r" {
		t.Errorf("annotations = %v, want the sandbox key under %s", job.Annotations, annotationKey)
	}
	if pod.NodeSelector["factory.autobutler.org/workers"] != "true" || len(pod.Tolerations) != 1 {
		t.Errorf("nodeSelector = %v, tolerations = %v, want the configured ones", pod.NodeSelector, pod.Tolerations)
	}
	// Total resources across worker + session equal configured pod total.
	totalEph := c.Resources.Requests[corev1.ResourceEphemeralStorage].DeepCopy()
	totalEph.Add(sess.Resources.Requests[corev1.ResourceEphemeralStorage])
	if !totalEph.Equal(testConfig.Resources.Requests[corev1.ResourceEphemeralStorage]) {
		t.Errorf("combined ephemeral-storage request = %s, want 10Gi", totalEph.String())
	}
	totalMem := c.Resources.Limits[corev1.ResourceMemory].DeepCopy()
	totalMem.Add(sess.Resources.Limits[corev1.ResourceMemory])
	if !totalMem.Equal(testConfig.Resources.Limits[corev1.ResourceMemory]) {
		t.Errorf("combined memory limit = %s, want 8Gi", totalMem.String())
	}

	// Pod Security "restricted" admits only pods like this.
	psc, sc, ssc := pod.SecurityContext, c.SecurityContext, sess.SecurityContext
	if psc == nil || psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot || psc.FSGroup == nil || *psc.FSGroup != workerGID ||
		psc.SeccompProfile == nil || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod securityContext = %+v, want runAsNonRoot, fsGroup=1000, and RuntimeDefault seccomp", psc)
	}
	if sc == nil || sc.RunAsUser == nil || *sc.RunAsUser != workerUID || sc.RunAsGroup == nil || *sc.RunAsGroup != workerGID ||
		sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation || sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
		t.Errorf("worker securityContext = %+v, want uid 1000, gid 1000, no privilege escalation, ALL dropped", sc)
	}
	if ssc == nil || ssc.RunAsUser == nil || *ssc.RunAsUser != sessionUID || ssc.RunAsGroup == nil || *ssc.RunAsGroup != workerGID ||
		ssc.AllowPrivilegeEscalation == nil || *ssc.AllowPrivilegeEscalation || ssc.Capabilities == nil || len(ssc.Capabilities.Drop) != 1 || ssc.Capabilities.Drop[0] != "ALL" {
		t.Errorf("session securityContext = %+v, want uid 1001, gid 1000, no privilege escalation, ALL dropped", ssc)
	}

	// Worker mounts all 4 volumes; session mounts only workspace and session-socket.
	workerMounts := map[string]string{}
	for _, m := range c.VolumeMounts {
		workerMounts[m.Name] = m.MountPath
	}
	if len(workerMounts) != 4 || workerMounts[tokenVolume] != tokenDir || workerMounts[clonesVolume] != ClonesDir ||
		workerMounts[workspaceVolume] != WorkspaceDir || workerMounts[sessionSocketVolume] != SessionSocketDir {
		t.Errorf("worker mounts = %v, want token, clones, workspace, session-socket", workerMounts)
	}
	sessionMounts := map[string]string{}
	for _, m := range sess.VolumeMounts {
		sessionMounts[m.Name] = m.MountPath
	}
	if len(sessionMounts) != 2 || sessionMounts[workspaceVolume] != WorkspaceDir || sessionMounts[sessionSocketVolume] != SessionSocketDir {
		t.Errorf("session mounts = %v, want workspace and session-socket only", sessionMounts)
	}
	if len(pod.Volumes) != 4 || pod.Volumes[0].Projected == nil || pod.Volumes[1].EmptyDir == nil ||
		pod.Volumes[2].EmptyDir == nil || pod.Volumes[3].EmptyDir == nil {
		t.Fatalf("volumes = %+v, want projected token and 3 emptyDir volumes", pod.Volumes)
	}
	tok := pod.Volumes[0].Projected.Sources[0].ServiceAccountToken
	if tok == nil || tok.Audience != tokenAudience || tok.Path != tokenFile {
		t.Errorf("token projection = %+v, want audience %q at %q", tok, tokenAudience, tokenFile)
	}
}

func TestJobsEnsureModelProxyOmitsSecretAndSetsEnv(t *testing.T) {
	t.Parallel()
	client := fake.NewClientset()
	cfg := testConfig
	cfg.ModelProxy = true
	j, err := NewJobs(client, &rest.Config{Host: "https://kube.example:6443"}, cfg)
	if err != nil {
		t.Fatalf("NewJobs: %v", err)
	}
	if _, err := j.Ensure(t.Context(), "worker-p1", "item-1/o/r", ""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	job, err := client.BatchV1().Jobs("factory-workers").Get(t.Context(), "worker-p1", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	workerEnv := map[string]string{}
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		workerEnv[e.Name] = e.Value
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			workerEnv[e.Name] = "secret:" + e.ValueFrom.SecretKeyRef.Name
		}
	}
	if workerEnv["FACTORY_MODEL_PROXY"] != "true" {
		t.Errorf("FACTORY_MODEL_PROXY = %q, want true", workerEnv["FACTORY_MODEL_PROXY"])
	}
	if v, ok := workerEnv["ANTHROPIC_API_KEY"]; ok {
		t.Errorf("worker ANTHROPIC_API_KEY = %q, want it omitted when ModelProxy is true", v)
	}
	for _, e := range job.Spec.Template.Spec.InitContainers[0].Env {
		if e.Name == "ANTHROPIC_API_KEY" {
			t.Errorf("session container has ANTHROPIC_API_KEY when ModelProxy is true")
		}
	}
}

func TestSplitResourcesConservesTotalAndRespectsBounds(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		total corev1.ResourceRequirements
	}{
		{
			name: "dev cluster quota values",
			total: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("250m"),
					corev1.ResourceMemory:           resource.MustParse("512Mi"),
					corev1.ResourceEphemeralStorage: resource.MustParse("1Gi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("2"),
					corev1.ResourceMemory:           resource.MustParse("2Gi"),
					corev1.ResourceEphemeralStorage: resource.MustParse("4Gi"),
				},
			},
		},
		{
			name: "production defaults",
			total: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("1"),
					corev1.ResourceMemory:           resource.MustParse("2Gi"),
					corev1.ResourceEphemeralStorage: resource.MustParse("10Gi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("4"),
					corev1.ResourceMemory:           resource.MustParse("8Gi"),
					corev1.ResourceEphemeralStorage: resource.MustParse("20Gi"),
				},
			},
		},
		{
			name: "guaranteed qos equal request and limit",
			total: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
			},
		},
		{
			name: "tiny quantities",
			total: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1m")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2m")},
			},
		},
		{
			name:  "empty",
			total: corev1.ResourceRequirements{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w, s := splitResources(tc.total)
			for name, want := range tc.total.Requests {
				wq, sq := w.Requests[name], s.Requests[name]
				got := wq.DeepCopy()
				got.Add(sq)
				if !got.Equal(want) {
					t.Errorf("request %s: %s + %s = %s, want %s", name, wq.String(), sq.String(), got.String(), want.String())
				}
			}
			for name, want := range tc.total.Limits {
				wq, sq := w.Limits[name], s.Limits[name]
				got := wq.DeepCopy()
				got.Add(sq)
				if !got.Equal(want) {
					t.Errorf("limit %s: %s + %s = %s, want %s", name, wq.String(), sq.String(), got.String(), want.String())
				}
			}
			for name, lim := range w.Limits {
				if req, ok := w.Requests[name]; ok && req.Cmp(lim) > 0 {
					t.Errorf("worker %s: request %s > limit %s", name, req.String(), lim.String())
				}
			}
			for name, lim := range s.Limits {
				if req, ok := s.Requests[name]; ok && req.Cmp(lim) > 0 {
					t.Errorf("session %s: request %s > limit %s", name, req.String(), lim.String())
				}
			}
		})
	}
}

// TestJobsEnsureRunsTheChainsImage runs a sandbox in the image it is given
// instead of the configured one; everything else stays the same.
func TestJobsEnsureRunsTheChainsImage(t *testing.T) {
	t.Parallel()
	j, client := newTestJobs(t)
	const image = "ghcr.io/autobutler-org/quark-worker:1.4.0"
	sb, err := j.Ensure(t.Context(), "worker-q", "item-1/o/quark", image)
	if err != nil || sb.Image != image {
		t.Fatalf("Ensure = %+v, %v; want image %s", sb, err, image)
	}
	job, err := client.BatchV1().Jobs("factory-workers").Get(t.Context(), "worker-q", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if c := job.Spec.Template.Spec.Containers[0]; c.Image != image || strings.Join(c.Args, " ") != "worker" {
		t.Errorf("worker container %s %v, want %s running worker", c.Image, c.Args, image)
	}
	if s := job.Spec.Template.Spec.InitContainers[0]; s.Image != image {
		t.Errorf("session container image = %s, want %s", s.Image, image)
	}
	listed, err := j.List(t.Context())
	if err != nil || len(listed) != 1 || listed[0].Image != image {
		t.Errorf("List = %+v, %v; want the image read back", listed, err)
	}
}

func TestJobsEnsureLeavesExistingJob(t *testing.T) {
	t.Parallel()
	existing := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-a1", Namespace: "factory-workers", Labels: workerLabels()},
		Status:     batchv1.JobStatus{Active: 1, Ready: new(int32(1))},
	}
	j, _ := newTestJobs(t, existing)

	sb, err := j.Ensure(t.Context(), "worker-a1", "item-1/o/r", "")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if sb.Phase != PhaseRunning {
		t.Errorf("phase = %q, want running from the existing Job", sb.Phase)
	}
}

func TestJobsEnsureRejectsEmptyName(t *testing.T) {
	t.Parallel()
	j, _ := newTestJobs(t)
	if _, err := j.Ensure(t.Context(), "", "k", ""); err == nil {
		t.Error("Ensure(\"\") succeeded, want an error")
	}
}

func TestJobsStatusPhases(t *testing.T) {
	t.Parallel()
	condition := func(typ batchv1.JobConditionType) []batchv1.JobCondition {
		return []batchv1.JobCondition{{Type: typ, Status: corev1.ConditionTrue}}
	}
	tests := []struct {
		name   string
		status batchv1.JobStatus
		want   Phase
	}{
		{"just created", batchv1.JobStatus{}, PhasePending},
		{"pod scheduled, not ready", batchv1.JobStatus{Active: 1, Ready: new(int32(0))}, PhasePending},
		{"pod ready", batchv1.JobStatus{Active: 1, Ready: new(int32(1))}, PhaseRunning},
		{"complete", batchv1.JobStatus{Conditions: condition(batchv1.JobComplete)}, PhaseSucceeded},
		{"failed", batchv1.JobStatus{Conditions: condition(batchv1.JobFailed)}, PhaseFailed},
		{"failure target before failed", batchv1.JobStatus{Active: 1, Ready: new(int32(1)), Conditions: condition(batchv1.JobFailureTarget)}, PhaseFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "w", Namespace: "factory-workers", Labels: workerLabels()},
				Status:     tt.status,
			}
			j, _ := newTestJobs(t, job)
			sb, err := j.Status(t.Context(), "w")
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if sb.Phase != tt.want {
				t.Errorf("phase = %q, want %q", sb.Phase, tt.want)
			}
		})
	}
}

func TestJobsStatusNotFound(t *testing.T) {
	t.Parallel()
	j, _ := newTestJobs(t)
	if _, err := j.Status(t.Context(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestJobsListOnlyFactoryJobs(t *testing.T) {
	t.Parallel()
	mine := func(name string) *batchv1.Job {
		return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "factory-workers", Labels: workerLabels(), Annotations: map[string]string{annotationKey: "i/" + name},
		}}
	}
	other := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "factory-workers"}}
	j, _ := newTestJobs(t, mine("w2"), other, mine("w1"))

	list, err := j.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 || list[0] != (Sandbox{Name: "w1", Key: "i/w1", Phase: PhasePending}) || list[1].Name != "w2" {
		t.Errorf("List = %+v, want w1 and w2 only, in name order, with their keys", list)
	}
}

func TestJobsDestroy(t *testing.T) {
	t.Parallel()
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "w", Namespace: "factory-workers", Labels: workerLabels()}}
	j, client := newTestJobs(t, job)

	if err := j.Destroy(t.Context(), "w"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if _, err := client.BatchV1().Jobs("factory-workers").Get(t.Context(), "w", metav1.GetOptions{}); err == nil {
		t.Error("job still exists after Destroy")
	}
	if err := j.Destroy(t.Context(), "w"); err != nil {
		t.Errorf("Destroy of a missing sandbox: %v, want nil", err)
	}
}

type recordingExecutor struct {
	opts remotecommand.StreamOptions
}

func (r *recordingExecutor) Stream(remotecommand.StreamOptions) error {
	return errors.New("not used")
}

func (r *recordingExecutor) StreamWithContext(_ context.Context, opts remotecommand.StreamOptions) error {
	r.opts = opts
	return nil
}

func workerPod(name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name + "-x7k2p",
			Namespace: "factory-workers",
			Labels:    map[string]string{batchv1.JobNameLabel: name},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func TestJobsExec(t *testing.T) {
	t.Parallel()
	j, _ := newTestJobs(t, workerPod("w", corev1.PodRunning))
	exec := &recordingExecutor{}
	var gotURL *url.URL
	j.newExecutor = func(u *url.URL) (remotecommand.Executor, error) {
		gotURL = u
		return exec, nil
	}
	var out strings.Builder
	in := strings.NewReader("ls\n")

	err := j.Exec(t.Context(), "w", ExecRequest{Command: []string{"sh", "-c", "git status"}, Stdin: in, Stdout: &out, TTY: true})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if gotURL == nil {
		t.Fatal("no executor was built")
	}
	if want := "/api/v1/namespaces/factory-workers/pods/w-x7k2p/exec"; gotURL.Path != want {
		t.Errorf("exec path = %q, want %q", gotURL.Path, want)
	}
	q := gotURL.Query()
	if got := q["command"]; strings.Join(got, "|") != "sh|-c|git status" {
		t.Errorf("command = %v", got)
	}
	if q.Get("container") != workerContainer || q.Get("stdin") != "true" || q.Get("stdout") != "true" || q.Get("tty") != "true" {
		t.Errorf("query = %v, want container=%s stdin stdout tty", q, workerContainer)
	}
	if q.Has("stderr") && q.Get("stderr") == "true" {
		t.Errorf("stderr requested with no Stderr writer: %v", q)
	}
	if exec.opts.Stdin != in || exec.opts.Stdout != &out || !exec.opts.Tty {
		t.Errorf("stream options = %+v, want the request's streams and TTY", exec.opts)
	}
}

func TestJobsExecErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		pods []any
		req  ExecRequest
		want error
	}{
		{"no pod", nil, ExecRequest{Command: []string{"true"}}, ErrNotFound},
		{"pod pending", []any{workerPod("w", corev1.PodPending)}, ExecRequest{Command: []string{"true"}}, ErrNotRunning},
		{"pod finished", []any{workerPod("w", corev1.PodSucceeded)}, ExecRequest{Command: []string{"true"}}, ErrNotRunning},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			j, _ := newTestJobs(t, tt.pods...)
			j.newExecutor = func(*url.URL) (remotecommand.Executor, error) {
				t.Error("executor built for a sandbox that cannot exec")
				return &recordingExecutor{}, nil
			}
			if err := j.Exec(t.Context(), "w", tt.req); !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
		})
	}

	t.Run("empty command", func(t *testing.T) {
		t.Parallel()
		j, _ := newTestJobs(t, workerPod("w", corev1.PodRunning))
		if err := j.Exec(t.Context(), "w", ExecRequest{}); err == nil {
			t.Error("Exec with no command succeeded, want an error")
		}
	})
}

func TestJobsEnsurePreviewLabelsAndName(t *testing.T) {
	t.Parallel()
	dnsLabel := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

	keys := []string{
		"b2e9c0de-0000-4000-8000-000000000001/autobutler-org/factory/preview",
		"b2e9c0de-0000-4000-8000-000000000001/autobutler-org/very-long-repository-name-that-would-exceed-dns-limits/preview",
		"item_1/Org.Name/Repo_Name/preview",
	}
	for _, key := range keys {
		name := PreviewJobName(key)
		if len(name) > 50 {
			t.Errorf("PreviewJobName(%q) = %q (len %d), want <= 50", key, name, len(name))
		}
		if !dnsLabel.MatchString(name) {
			t.Errorf("PreviewJobName(%q) = %q, not a valid DNS label", key, name)
		}
		if !strings.HasPrefix(name, "fw-") || !strings.Contains(name, "-preview-") {
			t.Errorf("PreviewJobName(%q) = %q, want fw-...-preview-... shape", key, name)
		}
		if name2 := PreviewJobName(key); name2 == name {
			t.Errorf("PreviewJobName(%q) returned duplicate %q", key, name)
		}
	}

	j, client := newTestJobs(t)
	prevKey := "b2e9c0de-0000-4000-8000-000000000001/o/web/preview"
	prevName := PreviewJobName(prevKey)
	if _, err := j.Ensure(t.Context(), prevName, prevKey, ""); err != nil {
		t.Fatalf("Ensure preview: %v", err)
	}
	prevJob, err := client.BatchV1().Jobs("factory-workers").Get(t.Context(), prevName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get preview job: %v", err)
	}
	if prevJob.Labels[LabelPreview] != "true" {
		t.Errorf("preview job labels = %v, want %s=true", prevJob.Labels, LabelPreview)
	}
	if prevJob.Spec.Template.Labels[LabelPreview] != "true" {
		t.Errorf("preview pod template labels = %v, want %s=true", prevJob.Spec.Template.Labels, LabelPreview)
	}

	// Normal Jobs must not carry LabelPreview.
	if _, err := j.Ensure(t.Context(), "worker-norm", "b2e9c0de-0000-4000-8000-000000000001/o/web", ""); err != nil {
		t.Fatalf("Ensure normal: %v", err)
	}
	normJob, err := client.BatchV1().Jobs("factory-workers").Get(t.Context(), "worker-norm", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get normal job: %v", err)
	}
	if _, ok := normJob.Labels[LabelPreview]; ok {
		t.Errorf("normal job unexpectedly carries %s: %v", LabelPreview, normJob.Labels)
	}
	if _, ok := normJob.Spec.Template.Labels[LabelPreview]; ok {
		t.Errorf("normal pod template unexpectedly carries %s: %v", LabelPreview, normJob.Spec.Template.Labels)
	}
}
