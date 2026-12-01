package env

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubotdev/kubox/internal/slice"
)

const (
	DrillDependencyRestart = "dependency-restart"
	DrillScaleLoad         = "scale-under-load"
	DrillVolumeSurvives    = "volume-survives"
	defaultDrillTimeout    = 2 * time.Minute
	drillPollInterval      = 2 * time.Second
)

type DrillSpec struct {
	Type       string
	Dependency string
	Script     string
	Timeout    time.Duration
}

func (s *DrillSpec) normalize() {
	if s.Timeout <= 0 {
		s.Timeout = defaultDrillTimeout
	}
}

type DrillPhase struct {
	Name       string `json:"name"`
	Status     string `json:"status"` // pass | timeout | failed | skipped
	DurationMS int64  `json:"duration_ms,omitempty"`
	Message    string `json:"message,omitempty"`
}

type DrillDetail struct {
	Target string       `json:"target"`
	Fault  string       `json:"fault"`
	Phases []DrillPhase `json:"phases"`
}

type DrillResult struct {
	Check       Check
	Environment EnvHealth
}

type DrillSetupError struct{ Msg string }

func (e *DrillSetupError) Error() string { return e.Msg }

func setupErrf(format string, a ...any) error {
	return &DrillSetupError{Msg: fmt.Sprintf(format, a...)}
}

func (m *Manager) RunDrill(ctx context.Context, envName string, spec DrillSpec) (*DrillResult, error) {
	spec.normalize()
	switch spec.Type {
	case DrillDependencyRestart, DrillScaleLoad, DrillVolumeSurvives:
	default:
		return nil, fmt.Errorf("unknown drill type %q (supported: %s, %s, %s)",
			spec.Type, DrillDependencyRestart, DrillScaleLoad, DrillVolumeSurvives)
	}

	health, err := m.CheckEnv(ctx, envName)
	if err != nil {
		return nil, err
	}
	if !health.Healthy {
		return &DrillResult{Environment: *health}, nil
	}

	ns := slice.EnvNamespace(envName)
	var check Check
	switch spec.Type {
	case DrillDependencyRestart, DrillVolumeSurvives:
		if err := m.requireDependencyTarget(ctx, envName, ns, spec); err != nil {
			return nil, err
		}
		if spec.Type == DrillDependencyRestart {
			check, err = m.runDependencyRestart(ctx, envName, ns, spec)
		} else {
			var volPath string
			volPath, err = m.dependencyVolumePath(ctx, ns, spec.Dependency)
			if err != nil {
				return nil, err
			}
			check, err = m.runVolumeSurvives(ctx, envName, ns, spec, volPath)
		}
		if err != nil {
			return nil, err
		}
	case DrillScaleLoad:
		if spec.Script == "" {
			return nil, fmt.Errorf("%s requires a k6 script (--script)", spec.Type)
		}
		check, err = m.runScaleUnderLoad(ctx, envName, ns, spec)
		if err != nil {
			return nil, err
		}
	}
	return &DrillResult{Check: check, Environment: *health}, nil
}

func (m *Manager) requireDependencyTarget(ctx context.Context, envName, ns string, spec DrillSpec) error {
	if spec.Dependency == "" {
		return fmt.Errorf("%s requires a target dependency (--dependency)", spec.Type)
	}
	if spec.Dependency == envName {
		return setupErrf(
			"target %q is the app itself — restart it with `kubox exec %s -- kubectl delete pod -l app=%s`",
			spec.Dependency, envName, envName)
	}
	svc, err := m.Client.CoreV1().Services(ns).Get(ctx, spec.Dependency, metav1.GetOptions{})
	if err != nil || svc.Labels[LabelEnv] != envName {
		return setupErrf("dependency %q is not a service of environment %q", spec.Dependency, envName)
	}
	return nil
}

type phaseRecorder struct {
	phases []DrillPhase
	ok     bool
}

func newPhaseRecorder() *phaseRecorder { return &phaseRecorder{ok: true} }

func (r *phaseRecorder) record(ctx context.Context, name string, fn func() (string, error)) {
	if !r.ok {
		r.phases = append(r.phases, DrillPhase{Name: name, Status: "skipped"})
		return
	}
	t0 := time.Now()
	msg, err := fn()
	ph := DrillPhase{
		Name:       name,
		Status:     "pass",
		DurationMS: time.Since(t0).Milliseconds(),
		Message:    msg,
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			ph.Status = "timeout"
		} else {
			ph.Status = "failed"
		}
		if msg == "" {
			ph.Message = err.Error()
		}
		r.ok = false
	}
	r.phases = append(r.phases, ph)
}

func (m *Manager) runDependencyRestart(ctx context.Context, envName, ns string, spec DrillSpec) (Check, error) {
	target := spec.Dependency
	start := time.Now()

	appPort, err := m.appPort(ctx, ns, envName)
	if err != nil {
		return Check{}, err
	}
	healthPath := m.appHealthPath(ctx, ns)

	snapshot, err := m.podUIDs(ctx, ns, target)
	if err != nil {
		return Check{}, err
	}

	detail := DrillDetail{Target: target, Fault: "delete-pods"}
	rec := newPhaseRecorder()

	rec.record(ctx, "inject", func() (string, error) { return m.injectDepRestart(ctx, ns, target) })
	rec.record(ctx, "dependency_ready", func() (string, error) {
		return m.waitDepReady(ctx, ns, target, snapshot, spec.Timeout)
	})
	rec.record(ctx, "app_recovered", func() (string, error) {
		return m.waitAppHealthy(ctx, envName, ns, appPort, healthPath, spec.Timeout)
	})
	rec.record(ctx, "app_replicas_ready", func() (string, error) {
		return m.waitAppReplicas(ctx, ns, envName, spec.Timeout)
	})
	rec.record(ctx, "settle", func() (string, error) {
		return m.settle(ctx, envName, ns, target, appPort, healthPath, spec.Timeout)
	})

	return buildDrillCheck(CheckTypeDrillDepRestart, detail, rec, start,
		func(phases []DrillPhase) Finding { return passFinding(phases, spec.Timeout) },
		func(phases []DrillPhase) Finding { return failFinding(phases, target, spec.Timeout) }), nil
}

func buildDrillCheck(checkType string, detail DrillDetail, rec *phaseRecorder, start time.Time,
	pass, fail func([]DrillPhase) Finding) Check {
	detail.Phases = rec.phases
	check := Check{
		Type:       checkType,
		Status:     CheckPass,
		DurationMS: time.Since(start).Milliseconds(),
	}
	if b, err := json.Marshal(detail); err == nil {
		check.Detail = b
	}
	if rec.ok {
		check.Findings = append(check.Findings, pass(rec.phases))
	} else {
		check.Status = CheckFail
		check.Findings = append(check.Findings, fail(rec.phases))
	}
	return check
}

func passFinding(phases []DrillPhase, timeout time.Duration) Finding {
	depReady := phaseDuration(phases, "dependency_ready")
	appRec := phaseDuration(phases, "app_recovered")
	// Same metric and bound as the app_recovered failure finding, so Actual never exceeds Expected on a pass.
	return Finding{
		Metric:   "app_recovery_seconds",
		Expected: fmt.Sprintf("<%s", timeout),
		Actual:   fmt.Sprintf("%.1f", appRec.Seconds()),
		Message: fmt.Sprintf("dependency restarted in %s; app recovered %s after injection",
			depReady.Round(100*time.Millisecond), appRec.Round(100*time.Millisecond)),
	}
}

func failFinding(phases []DrillPhase, target string, timeout time.Duration) Finding {
	for _, ph := range phases {
		if ph.Status == "pass" || ph.Status == "skipped" {
			continue
		}
		switch ph.Name {
		case "inject":
			return Finding{
				Metric:   "inject",
				Expected: "pod(s) deleted",
				Actual:   ph.Status,
				Message:  fmt.Sprintf("could not inject fault: %s", ph.Message),
			}
		case "dependency_ready":
			return Finding{
				Metric:   "dependency_ready_seconds",
				Expected: fmt.Sprintf("<%s", timeout),
				Actual:   fmt.Sprintf("timeout after %s", timeout),
				Message: fmt.Sprintf("%s did not become ready within %s — the dependency itself failed to recover",
					target, timeout),
			}
		case "data_survives":
			return Finding{
				Metric:   "volume_data",
				Expected: "probe file survives the pod restart",
				Actual:   ph.Message,
				Message: fmt.Sprintf("data did not survive: %s — was a PVC actually mounted? (emptyDir or image-local data dies with the pod)",
					ph.Message),
			}
		case "app_recovered":
			depReady := phaseDuration(phases, "dependency_ready")
			return Finding{
				Metric:   "app_recovery_seconds",
				Expected: fmt.Sprintf("<%s", timeout),
				Actual:   fmt.Sprintf("timeout after %s", timeout),
				Message: fmt.Sprintf("%s restarted in %s, but the app never recovered within %s — likely missing reconnect/error-handling logic",
					target, depReady.Round(100*time.Millisecond), timeout),
			}
		case "app_replicas_ready":
			return Finding{
				Metric:   "app_replicas",
				Expected: "all replicas available",
				Actual:   ph.Message,
				Message:  fmt.Sprintf("app did not return to full capacity: %s", ph.Message),
			}
		case "settle":
			return Finding{
				Metric:   "steady_state",
				Expected: "app healthy after settling",
				Actual:   ph.Message,
				Message:  fmt.Sprintf("app unhealthy again after recovery: %s", ph.Message),
			}
		}
	}
	return Finding{Message: "drill failed"}
}

func phaseDuration(phases []DrillPhase, name string) time.Duration {
	for _, ph := range phases {
		if ph.Name == name {
			return time.Duration(ph.DurationMS) * time.Millisecond
		}
	}
	return 0
}

func phaseMessage(phases []DrillPhase, name string) string {
	for _, ph := range phases {
		if ph.Name == name {
			return ph.Message
		}
	}
	return ""
}

// volume-survives

func (m *Manager) runVolumeSurvives(ctx context.Context, envName, ns string, spec DrillSpec, volPath string) (Check, error) {
	target := spec.Dependency
	start := time.Now()

	appPort, err := m.appPort(ctx, ns, envName)
	if err != nil {
		return Check{}, err
	}
	healthPath := m.appHealthPath(ctx, ns)

	snapshot, err := m.podUIDs(ctx, ns, target)
	if err != nil {
		return Check{}, err
	}
	nonce := fmt.Sprintf("kubox-%d", time.Now().UnixNano())

	detail := DrillDetail{Target: target, Fault: "delete-pods"}
	rec := newPhaseRecorder()

	rec.record(ctx, "inject", func() (string, error) {
		pod, err := m.readyPodFor(ctx, ns, target, nil)
		if err != nil {
			return "", fmt.Errorf("no pod to probe: %w", err)
		}
		podName, container := probeTarget(pod)
		if _, err := m.probeFileFn(ctx, ns, podName, container, volPath, nonce); err != nil {
			return "", fmt.Errorf("write probe file: %w", err)
		}
		return m.injectDepRestart(ctx, ns, target)
	})
	rec.record(ctx, "dependency_ready", func() (string, error) {
		return m.waitDepReady(ctx, ns, target, snapshot, spec.Timeout)
	})
	rec.record(ctx, "data_survives", func() (string, error) {
		return m.waitProbeMatches(ctx, ns, target, volPath, nonce, snapshot, spec.Timeout)
	})
	rec.record(ctx, "app_recovered", func() (string, error) {
		return m.waitAppHealthy(ctx, envName, ns, appPort, healthPath, spec.Timeout)
	})
	rec.record(ctx, "settle", func() (string, error) {
		return m.settle(ctx, envName, ns, target, appPort, healthPath, spec.Timeout)
	})

	return buildDrillCheck(CheckTypeDrillVolume, detail, rec, start,
		func(phases []DrillPhase) Finding { return volumePassFinding(target, volPath) },
		func(phases []DrillPhase) Finding { return failFinding(phases, target, spec.Timeout) }), nil
}

func (m *Manager) dependencyVolumePath(ctx context.Context, ns, dep string) (string, error) {
	n, err := m.Client.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	dir := n.Annotations[AnnotationSliceDir]
	if dir == "" {
		return "", setupErrf("namespace %s records no slice directory — volume-survives reads dependencies[].volume from kubox.yaml", ns)
	}
	s, _, err := slice.Load(dir)
	if err != nil {
		return "", setupErrf("load slice %s: %v", dir, err)
	}
	for _, d := range s.Dependencies {
		if d.Name != dep {
			continue
		}
		if d.Volume == nil {
			return "", setupErrf("service %q declares no volume — add dependencies[].volume (size + path) to kubox.yaml and run `kubox up` again", dep)
		}
		return d.Volume.Path, nil
	}
	return "", setupErrf("service %q is not a dependency of slice %s", dep, dir)
}

func (m *Manager) readyPodFor(ctx context.Context, ns, target string, skip map[string]bool) (*corev1.Pod, error) {
	pods, err := m.Client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
		LabelSelector: "app=" + target,
	})
	if err != nil {
		return nil, err
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if skip[string(p.UID)] || p.DeletionTimestamp != nil {
			continue
		}
		if podReady(p) {
			return p, nil
		}
	}
	return nil, fmt.Errorf("no ready pod for %q", target)
}

func probeTarget(p *corev1.Pod) (name, container string) {
	if len(p.Spec.Containers) > 0 {
		container = p.Spec.Containers[0].Name
	}
	return p.Name, container
}

func (m *Manager) probeFileInPod(ctx context.Context, ns, pod, container, path, value string) (string, error) {
	probe := filepath.Join(path, ".kubox-probe")
	var cmd []string
	op := "read"
	if value != "" {
		op = "write"
		cmd = []string{"sh", "-c", fmt.Sprintf("printf '%%s' '%s' > '%s'", value, probe)}
	} else {
		cmd = []string{"sh", "-c", fmt.Sprintf("cat '%s'", probe)}
	}
	res, err := m.execInPod(ctx, ns, pod, container, cmd)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("probe file %s failed (exit %d): %s", op, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return res.Stdout, nil
}

func (m *Manager) waitProbeMatches(ctx context.Context, ns, target, volPath, nonce string, skip map[string]bool, timeout time.Duration) (string, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var lastErr error
	for {
		pod, err := m.readyPodFor(pctx, ns, target, skip)
		if err == nil {
			podName, container := probeTarget(pod)
			got, err := m.probeFileFn(pctx, ns, podName, container, volPath, "")
			switch {
			case err != nil:
				lastErr = err
			case strings.TrimSpace(got) == nonce:
				return fmt.Sprintf("probe file identical on replacement pod %s", podName), nil
			default:
				return fmt.Sprintf("probe file read back as %q after restart", strings.TrimSpace(got)),
					fmt.Errorf("probe file content changed across the restart")
			}
		} else {
			lastErr = err
		}
		select {
		case <-pctx.Done():
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return fmt.Sprintf("probe file not re-readable within %s (%v)", timeout, lastErr),
				context.DeadlineExceeded
		case <-time.After(drillPollInterval):
		}
	}
}

func volumePassFinding(target, volPath string) Finding {
	return Finding{
		Metric:   "volume_data",
		Expected: "probe file survives the pod restart",
		Actual:   "identical after restart",
		Message: fmt.Sprintf("%s kept its data: probe file at %s identical after the pod was replaced",
			target, volPath),
	}
}

// scale-under-load

func (m *Manager) runScaleUnderLoad(ctx context.Context, envName, ns string, spec DrillSpec) (Check, error) {
	start := time.Now()
	hpa, err := m.Client.AutoscalingV2().HorizontalPodAutoscalers(ns).Get(ctx, envName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return Check{}, setupErrf("environment %q has no HPA — add app.scaling to kubox.yaml and run `kubox up` again", envName)
	}
	if err != nil {
		return Check{}, err
	}
	dep, err := m.Client.AppsV1().Deployments(ns).Get(ctx, envName, metav1.GetOptions{})
	if err != nil {
		return Check{}, fmt.Errorf("app deployment: %w", err)
	}
	baseline := int32(1)
	if dep.Spec.Replicas != nil {
		baseline = *dep.Spec.Replicas
	}
	if baseline >= hpa.Spec.MaxReplicas {
		return Check{}, setupErrf("app already at scaling.max (%d) — no headroom to scale up; raise app.scaling.max", hpa.Spec.MaxReplicas)
	}

	appPort, err := m.appPort(ctx, ns, envName)
	if err != nil {
		return Check{}, err
	}
	healthPath := m.appHealthPath(ctx, ns)

	detail := DrillDetail{Target: envName, Fault: "hpa-scale-under-load"}
	rec := newPhaseRecorder()
	run := &loadRun{ch: make(chan loadOutcome, 1)}

	rec.record(ctx, "baseline", func() (string, error) {
		return m.waitScalingActive(ctx, ns, envName, baseline, hpa.Spec.MaxReplicas, spec.Timeout)
	})
	rec.record(ctx, "scale_up", func() (string, error) {
		go func() {
			res, err := m.runLoad(ctx, envName, spec.Script)
			run.ch <- loadOutcome{res, err}
		}()
		return m.waitScaledUp(ctx, ns, envName, baseline, spec.Timeout, run)
	})
	rec.record(ctx, "load_slo", func() (string, error) {
		return awaitLoadSLO(ctx, run, spec.Timeout)
	})
	rec.record(ctx, "settle", func() (string, error) {
		return m.settle(ctx, envName, ns, envName, appPort, healthPath, spec.Timeout)
	})

	return buildDrillCheck(CheckTypeDrillScaleLoad, detail, rec, start,
		func(phases []DrillPhase) Finding { return scalePassFinding(phases, spec.Timeout) },
		scaleFailFinding), nil
}

func (m *Manager) runLoad(ctx context.Context, envName, script string) (*K6Result, error) {
	if m.loadFn != nil {
		return m.loadFn(ctx, envName, script)
	}
	return m.RunLoadTest(ctx, envName, script)
}

func (m *Manager) waitScalingActive(ctx context.Context, ns, appName string, baseline, max int32, timeout time.Duration) (string, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		hpa, err := m.Client.AutoscalingV2().HorizontalPodAutoscalers(ns).Get(pctx, appName, metav1.GetOptions{})
		if err != nil {
			return "", err
		}
		if cond := hpaCondition(hpa, autoscalingv2.ScalingActive); cond != nil && cond.Status == corev1.ConditionTrue {
			return fmt.Sprintf("scaling active at %d replicas (max %d)", baseline, max), nil
		}
		select {
		case <-pctx.Done():
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return scalingActiveHint(hpa, timeout), context.DeadlineExceeded
		case <-time.After(drillPollInterval):
		}
	}
}

func scalingActiveHint(hpa *autoscalingv2.HorizontalPodAutoscaler, timeout time.Duration) string {
	msg := fmt.Sprintf("HPA not active within %s — is metrics-server installed? (kubectl top nodes must return numbers)", timeout)
	if cond := hpaCondition(hpa, autoscalingv2.ScalingActive); cond != nil && cond.Message != "" {
		msg = fmt.Sprintf("HPA ScalingActive=False (%s: %s) — is metrics-server installed? (kubectl top nodes must return numbers)",
			cond.Reason, cond.Message)
	}
	return msg
}

func hpaCondition(hpa *autoscalingv2.HorizontalPodAutoscaler, condType autoscalingv2.HorizontalPodAutoscalerConditionType) *autoscalingv2.HorizontalPodAutoscalerCondition {
	for i := range hpa.Status.Conditions {
		if hpa.Status.Conditions[i].Type == condType {
			return &hpa.Status.Conditions[i]
		}
	}
	return nil
}

func (m *Manager) waitScaledUp(ctx context.Context, ns, appName string, baseline int32, timeout time.Duration, run *loadRun) (string, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	t0 := time.Now()
	for {
		dep, err := m.Client.AppsV1().Deployments(ns).Get(pctx, appName, metav1.GetOptions{})
		if err != nil {
			return "", err
		}
		cur := baseline
		if dep.Spec.Replicas != nil {
			cur = *dep.Spec.Replicas
		}
		if cur > baseline {
			return fmt.Sprintf("scaled %d → %d replicas under load after %s",
				baseline, cur, time.Since(t0).Round(100*time.Millisecond)), nil
		}
		if lo := run.poll(); lo != nil && lo.err != nil {
			return fmt.Sprintf("load run failed before scale-up: %v", lo.err), lo.err
		}
		select {
		case <-pctx.Done():
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if lo := run.poll(); lo != nil && lo.err == nil {
				return fmt.Sprintf("load finished but replicas stayed at %d — was it heavy/long enough to breach cpuPercent?", baseline),
					context.DeadlineExceeded
			}
			return fmt.Sprintf("replicas did not exceed %d within %s", baseline, timeout), context.DeadlineExceeded
		case <-time.After(drillPollInterval):
		}
	}
}

type loadOutcome struct {
	res *K6Result
	err error
}

type loadRun struct {
	ch  chan loadOutcome
	out *loadOutcome
}

func (r *loadRun) poll() *loadOutcome {
	if r.out != nil {
		return r.out
	}
	select {
	case o := <-r.ch:
		r.out = &o
		return &o
	default:
		return nil
	}
}

func (r *loadRun) wait(ctx context.Context) (*loadOutcome, error) {
	if r.out != nil {
		return r.out, nil
	}
	select {
	case o := <-r.ch:
		r.out = &o
		return &o, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func awaitLoadSLO(ctx context.Context, run *loadRun, timeout time.Duration) (string, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	lo, err := run.wait(pctx)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return fmt.Sprintf("k6 run did not finish within %s", timeout), context.DeadlineExceeded
	}
	if lo.err != nil {
		return fmt.Sprintf("k6 run failed: %v", lo.err), lo.err
	}
	res := lo.res
	if res.Status != "pass" {
		msg := failedThresholds(res)
		return msg, errors.New(msg)
	}
	return fmt.Sprintf("SLO met: %d requests, p95 %.1fms, rps %.1f",
		res.Summary.Requests, res.Summary.P95, res.Summary.RPS), nil
}

func failedThresholds(res *K6Result) string {
	names := make([]string, 0, len(res.Thresholds))
	for name := range res.Thresholds {
		names = append(names, name)
	}
	sort.Strings(names)
	var crossed []string
	for _, name := range names {
		if t := res.Thresholds[name]; !t.Pass {
			crossed = append(crossed, fmt.Sprintf("%s = %g", name, t.Value))
		}
	}
	if len(crossed) == 0 {
		return "k6 exited nonzero but no thresholds crossed (script error?)"
	}
	return "threshold not met: " + strings.Join(crossed, ", ")
}

func scalePassFinding(phases []DrillPhase, timeout time.Duration) Finding {
	up := phaseDuration(phases, "scale_up")
	return Finding{
		Metric:   "scale_up_seconds",
		Expected: fmt.Sprintf("<%s", timeout),
		Actual:   fmt.Sprintf("%.1f", up.Seconds()),
		Message: fmt.Sprintf("HPA scaled up in %s while k6 held load; thresholds held (%s)",
			up.Round(100*time.Millisecond), phaseMessage(phases, "load_slo")),
	}
}

func scaleFailFinding(phases []DrillPhase) Finding {
	for _, ph := range phases {
		if ph.Status == "pass" || ph.Status == "skipped" {
			continue
		}
		switch ph.Name {
		case "baseline":
			return Finding{
				Metric:   "scaling_active",
				Expected: "HPA ScalingActive=True",
				Actual:   ph.Status,
				Message:  ph.Message,
			}
		case "scale_up":
			return Finding{
				Metric:   "replicas",
				Expected: "replicas exceed the baseline under load",
				Actual:   ph.Message,
				Message:  fmt.Sprintf("app did not scale up: %s", ph.Message),
			}
		case "load_slo":
			return Finding{
				Metric:   "slo",
				Expected: "k6 thresholds pass",
				Actual:   ph.Message,
				Message:  fmt.Sprintf("load SLO not met: %s", ph.Message),
			}
		case "settle":
			return Finding{
				Metric:   "steady_state",
				Expected: "app healthy after the load",
				Actual:   ph.Message,
				Message:  fmt.Sprintf("app unhealthy after the load: %s", ph.Message),
			}
		}
	}
	return Finding{Message: "drill failed"}
}

// fault injection

func (m *Manager) injectDepRestart(ctx context.Context, ns, target string) (string, error) {
	pods, err := m.Client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
		LabelSelector: "app=" + target,
	})
	if err != nil {
		return "", err
	}
	deleted := 0
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		uid := p.UID
		err := m.Client.CoreV1().Pods(ns).Delete(ctx, p.Name, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid},
		})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return "", fmt.Errorf("delete pod %s: %w", p.Name, err)
		}
		deleted++
	}
	if deleted == 0 {
		return "", fmt.Errorf("no running pods found for %q", target)
	}
	return fmt.Sprintf("deleted %d pod(s) of %s", deleted, target), nil
}

func (m *Manager) podUIDs(ctx context.Context, ns, target string) (map[string]bool, error) {
	pods, err := m.Client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
		LabelSelector: "app=" + target,
	})
	if err != nil {
		return nil, err
	}
	uids := map[string]bool{}
	for i := range pods.Items {
		uids[string(pods.Items[i].UID)] = true
	}
	return uids, nil
}

// recovery observation

func (m *Manager) waitDepReady(ctx context.Context, ns, target string, old map[string]bool, timeout time.Duration) (string, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	t0 := time.Now()
	for {
		pods, err := m.Client.CoreV1().Pods(ns).List(pctx, metav1.ListOptions{
			LabelSelector: "app=" + target,
		})
		if err != nil {
			return "", err
		}
		for i := range pods.Items {
			p := &pods.Items[i]
			if old[string(p.UID)] || p.DeletionTimestamp != nil {
				continue
			}
			if podReady(p) {
				return fmt.Sprintf("%s ready again after %s", target,
					time.Since(t0).Round(100*time.Millisecond)), nil
			}
		}
		select {
		case <-pctx.Done():
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return fmt.Sprintf("%s not ready within %s", target, timeout), context.DeadlineExceeded
		case <-time.After(drillPollInterval):
		}
	}
}

func (m *Manager) waitAppHealthy(ctx context.Context, envName, ns string, port int32, healthPath string, timeout time.Duration) (string, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	t0 := time.Now()
	host := fmt.Sprintf("%s.%s.svc.cluster.local", envName, ns)
	for {
		if err := m.probeFn(pctx, envName, host, port, healthPath); err == nil {
			return fmt.Sprintf("app healthy again after %s",
				time.Since(t0).Round(100*time.Millisecond)), nil
		}
		select {
		case <-pctx.Done():
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return fmt.Sprintf("app did not recover within %s", timeout), context.DeadlineExceeded
		case <-time.After(drillPollInterval):
		}
	}
}

func (m *Manager) waitAppReplicas(ctx context.Context, ns, appName string, timeout time.Duration) (string, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		d, err := m.Client.AppsV1().Deployments(ns).Get(pctx, appName, metav1.GetOptions{})
		if err == nil {
			want := int32(1)
			if d.Spec.Replicas != nil {
				want = *d.Spec.Replicas
			}
			if d.Status.AvailableReplicas >= want {
				return fmt.Sprintf("%d/%d app replicas available", d.Status.AvailableReplicas, want), nil
			}
		} else if !apierrors.IsNotFound(err) {
			return "", err
		}
		select {
		case <-pctx.Done():
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			d, _ := m.Client.AppsV1().Deployments(ns).Get(context.WithoutCancel(pctx), appName, metav1.GetOptions{})
			have := int32(0)
			want := int32(1)
			if d != nil {
				have = d.Status.AvailableReplicas
				if d.Spec.Replicas != nil {
					want = *d.Spec.Replicas
				}
			}
			return fmt.Sprintf("%d/%d", have, want), context.DeadlineExceeded
		case <-time.After(drillPollInterval):
		}
	}
}

func (m *Manager) settle(ctx context.Context, envName, ns, target string, port int32, healthPath string, timeout time.Duration) (string, error) {
	settleFor := 5 * time.Second
	if half := timeout / 2; half < settleFor {
		settleFor = half
	}
	if settleFor < time.Second {
		settleFor = time.Second
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(settleFor):
	}
	host := fmt.Sprintf("%s.%s.svc.cluster.local", envName, ns)
	if err := m.probeFn(ctx, envName, host, port, healthPath); err != nil {
		return fmt.Sprintf("app unhealthy after settling: %v", err), err
	}
	pods, err := m.Client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
		LabelSelector: "app=" + target,
	})
	if err != nil {
		return "", err
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp == nil && podReady(p) {
			return fmt.Sprintf("steady for %s", settleFor), nil
		}
	}
	return fmt.Sprintf("%s not ready after settling", target), fmt.Errorf("%s not ready after settling", target)
}

// probes

func (m *Manager) appPort(ctx context.Context, ns, envName string) (int32, error) {
	svc, err := m.Client.CoreV1().Services(ns).Get(ctx, envName, metav1.GetOptions{})
	if err != nil {
		return 0, fmt.Errorf("app service %q not found: %w", envName, err)
	}
	if len(svc.Spec.Ports) == 0 {
		return 0, fmt.Errorf("app service %q has no ports", envName)
	}
	return svc.Spec.Ports[0].Port, nil
}

func (m *Manager) appHealthPath(ctx context.Context, ns string) string {
	n, err := m.Client.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	dir, ok := n.Annotations[AnnotationSliceDir]
	if !ok || dir == "" {
		return ""
	}
	s, _, err := slice.Load(dir)
	if err != nil || s.App.HealthCheck == nil {
		return ""
	}
	return s.App.HealthCheck.Path
}

func (m *Manager) defaultProbe(ctx context.Context, envName, host string, port int32, healthPath string) error {
	var script string
	if healthPath != "" {
		script = fmt.Sprintf("wget -qO- -T 3 http://%s:%d%s >/dev/null 2>&1", host, port, healthPath)
	} else {
		script = fmt.Sprintf("nc -z -w 3 %s %d >/dev/null 2>&1", host, port)
	}
	res, err := m.ExecToolbox(ctx, envName, []string{"sh", "-c", script})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("probe failed (exit %d)", res.ExitCode)
	}
	return nil
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
