package slice

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
)

type Slice struct {
	Name          string        `yaml:"name"`
	App           App           `yaml:"app"`
	Dependencies  []Dependency  `yaml:"dependencies"`
	Quotas        Quotas        `yaml:"quotas"`
	NetworkPolicy NetworkPolicy `yaml:"networkPolicy"`
	Toolbox       Toolbox       `yaml:"toolbox"`
	// Dir is where Load read this slice from: drills re-read kubox.yaml there in a later process.
	Dir string `yaml:"-"`
}

type App struct {
	Image       string            `yaml:"image"`
	Replicas    *int              `yaml:"replicas"`
	Port        int               `yaml:"port"`
	Env         map[string]string `yaml:"env"`
	Build       *Build            `yaml:"build"`
	Resources   Resources         `yaml:"resources"`
	Scaling     *Scaling          `yaml:"scaling"`
	HealthCheck *HealthCheck      `yaml:"healthcheck"`
}

type Scaling struct {
	Min        int `yaml:"min"`
	Max        int `yaml:"max"`
	CPUPercent int `yaml:"cpuPercent"`
}

type HealthCheck struct {
	Path                string `yaml:"path"`
	InitialDelaySeconds int    `yaml:"initialDelaySeconds"`
}

type Resources struct {
	RequestsCPU    string `yaml:"requestsCPU"`
	RequestsMemory string `yaml:"requestsMemory"`
	LimitsCPU      string `yaml:"limitsCPU"`
	LimitsMemory   string `yaml:"limitsMemory"`
}

type Build struct {
	Context    string `yaml:"context"`
	Dockerfile string `yaml:"dockerfile"`
}

type Dependency struct {
	Name      string            `yaml:"name"`
	Image     string            `yaml:"image"`
	Port      int               `yaml:"port"`
	Env       map[string]string `yaml:"env"`
	Resources Resources         `yaml:"resources"`
	Volume    *Volume           `yaml:"volume"`
}

type Volume struct {
	Size string `yaml:"size"`
	Path string `yaml:"path"`
}

type Quotas struct {
	CPU    string `yaml:"cpu"`
	Memory string `yaml:"memory"`
	Pods   string `yaml:"pods"`
}

type NetworkPolicy struct {
	Default string `yaml:"default"`
}

type Toolbox struct {
	Image string `yaml:"image"`
}

const DefaultToolboxImage = "ghcr.io/kubotdev/kubox-toolbox:latest"

func Load(dir string) (*Slice, string, error) {
	path := dir
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		path = filepath.Join(dir, "kubox.yaml")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, "", fmt.Errorf("read slice: %w", err)
	}
	var s Slice
	if err := yaml.Unmarshal(b, &s); err != nil {
		return nil, "", fmt.Errorf("parse kubox.yaml: %w", err)
	}
	s.Dir = filepath.Dir(path)
	if err := s.Validate(); err != nil {
		return nil, "", err
	}
	return &s, filepath.Dir(path), nil
}

func (s *Slice) Validate() error {
	if s.Name == "" {
		return fmt.Errorf("kubox.yaml: name is required")
	}
	if !validName(s.Name) {
		return fmt.Errorf("invalid environment name %q: must be a lowercase RFC 1123 label (a-z, 0-9, '-')", s.Name)
	}
	if s.App.Image == "" {
		return fmt.Errorf("kubox.yaml: app.image is required (the tag `kubox build` produces and `up` deploys)")
	}
	if s.App.Build != nil && s.App.Build.Context == "" {
		return fmt.Errorf("kubox.yaml: app.build.context is required when app.build is set")
	}
	if s.App.Build != nil && s.App.Build.Dockerfile == "" {
		s.App.Build.Dockerfile = "Dockerfile"
	}
	if s.App.Port == 0 {
		s.App.Port = 8080
	}
	if s.App.Replicas == nil {
		one := 1
		s.App.Replicas = &one
	}
	if s.Quotas.CPU == "" {
		s.Quotas.CPU = "2"
	}
	if s.Quotas.Memory == "" {
		s.Quotas.Memory = "4Gi"
	}
	if s.Quotas.Pods == "" {
		s.Quotas.Pods = "20"
	}
	if s.NetworkPolicy.Default == "" {
		s.NetworkPolicy.Default = "deny-all"
	}
	if s.Toolbox.Image == "" {
		s.Toolbox.Image = DefaultToolboxImage
	}
	s.App.Resources = s.App.Resources.withDefaults()
	for i := range s.Dependencies {
		s.Dependencies[i].Resources = s.Dependencies[i].Resources.withDefaults()
	}
	if s.App.Scaling != nil {
		if s.App.Scaling.Min == 0 {
			s.App.Scaling.Min = 1
		}
		if s.App.Scaling.Min < 1 {
			return fmt.Errorf("kubox.yaml: app.scaling.min must be >= 1, got %d", s.App.Scaling.Min)
		}
		if s.App.Scaling.Max == 0 {
			return fmt.Errorf("kubox.yaml: app.scaling.max is required")
		}
		if s.App.Scaling.Max < s.App.Scaling.Min {
			return fmt.Errorf("kubox.yaml: app.scaling.max (%d) must be >= min (%d)", s.App.Scaling.Max, s.App.Scaling.Min)
		}
		if s.App.Scaling.CPUPercent == 0 {
			s.App.Scaling.CPUPercent = 70
		}
		if s.App.Scaling.CPUPercent < 1 || s.App.Scaling.CPUPercent > 100 {
			return fmt.Errorf("kubox.yaml: app.scaling.cpuPercent must be 1-100, got %d", s.App.Scaling.CPUPercent)
		}
	}
	if s.App.HealthCheck != nil {
		if s.App.HealthCheck.Path == "" {
			return fmt.Errorf("kubox.yaml: app.healthcheck.path is required")
		}
		if s.App.HealthCheck.Path[0] != '/' {
			return fmt.Errorf("kubox.yaml: app.healthcheck.path must start with '/', got %q", s.App.HealthCheck.Path)
		}
		if !shellSafePath(s.App.HealthCheck.Path) {
			return fmt.Errorf("kubox.yaml: app.healthcheck.path contains characters that are not safe to run in a shell: %q", s.App.HealthCheck.Path)
		}
		if s.App.HealthCheck.InitialDelaySeconds == 0 {
			s.App.HealthCheck.InitialDelaySeconds = 5
		}
	}
	for i, d := range s.Dependencies {
		if d.Name == "" {
			return fmt.Errorf("kubox.yaml: dependencies[%d].name is required", i)
		}
		if d.Image == "" {
			return fmt.Errorf("kubox.yaml: dependencies[%d] %q needs an image", i, d.Name)
		}
		if d.Volume != nil {
			if d.Volume.Size == "" {
				return fmt.Errorf("kubox.yaml: dependencies[%d] %q volume.size is required", i, d.Name)
			}
			if d.Volume.Path == "" {
				return fmt.Errorf("kubox.yaml: dependencies[%d] %q volume.path is required", i, d.Name)
			}
			if !shellSafePath(d.Volume.Path) {
				return fmt.Errorf("kubox.yaml: dependencies[%d] %q volume.path must be an absolute path without shell metacharacters, got %q", i, d.Name, d.Volume.Path)
			}
		}
	}
	// Parse here: deploy.go hands these to resource.MustParse, which panics on bad input.
	qty := func(field, v string) error {
		if v == "" {
			return nil
		}
		if _, err := resource.ParseQuantity(v); err != nil {
			return fmt.Errorf("kubox.yaml: %s: invalid quantity %q", field, v)
		}
		return nil
	}
	qtys := [][2]string{
		{"quotas.cpu", s.Quotas.CPU},
		{"quotas.memory", s.Quotas.Memory},
		{"quotas.pods", s.Quotas.Pods},
		{"app.resources.requestsCPU", s.App.Resources.RequestsCPU},
		{"app.resources.requestsMemory", s.App.Resources.RequestsMemory},
		{"app.resources.limitsCPU", s.App.Resources.LimitsCPU},
		{"app.resources.limitsMemory", s.App.Resources.LimitsMemory},
	}
	for i, d := range s.Dependencies {
		p := fmt.Sprintf("dependencies[%d]", i)
		qtys = append(qtys,
			[2]string{p + ".resources.requestsCPU", d.Resources.RequestsCPU},
			[2]string{p + ".resources.requestsMemory", d.Resources.RequestsMemory},
			[2]string{p + ".resources.limitsCPU", d.Resources.LimitsCPU},
			[2]string{p + ".resources.limitsMemory", d.Resources.LimitsMemory},
		)
		if d.Volume != nil {
			qtys = append(qtys, [2]string{p + ".volume.size", d.Volume.Size})
		}
	}
	for _, q := range qtys {
		if err := qty(q[0], q[1]); err != nil {
			return err
		}
	}
	return nil
}

// SetName re-checks a name that came from a flag; Load validated the file's.
func (s *Slice) SetName(name string) error {
	s.Name = name
	return s.Validate()
}

// validName: EnvNamespace prefixes it, and Kubernetes namespaces are lowercase RFC 1123 labels.
func validName(name string) bool {
	if name == "" || name[0] == '-' || name[len(name)-1] == '-' {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
		default:
			return false
		}
	}
	return true
}

// shellSafePath: drills interpolate these paths into `sh -c`, so nothing may escape the quoting.
func shellSafePath(p string) bool {
	if p == "" || p[0] != '/' {
		return false
	}
	for _, r := range p {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '/', r == '.', r == '-', r == '_', r == '~', r == '%',
			r == '+', r == '=', r == '@', r == ':', r == ',', r == '?':
		default:
			return false
		}
	}
	return true
}

func (s *Slice) AppServiceName() string { return s.Name }

const (
	DefaultRequestsCPU    = "50m"
	DefaultRequestsMemory = "64Mi"
)

func (r Resources) withDefaults() Resources {
	if r.RequestsCPU == "" {
		r.RequestsCPU = DefaultRequestsCPU
	}
	if r.RequestsMemory == "" {
		r.RequestsMemory = DefaultRequestsMemory
	}
	return r
}

func EnvNamespace(envName string) string {
	return "kubox-" + envName
}

// DefaultTTL is the fallback time-to-live when none is given.
const DefaultTTL = time.Hour

func ParseTTL(s string) (time.Duration, error) {
	if s == "" {
		return DefaultTTL, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid ttl %q: %w", s, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("ttl must be positive, got %s", d)
	}
	return d, nil
}
