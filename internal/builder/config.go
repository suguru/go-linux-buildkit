package builder

import (
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/suguru/go-linux-buildkit/internal/dockerfile"
	"github.com/suguru/go-linux-buildkit/internal/oci"
)

func metadata(l *oci.Layout, s dockerfile.Step, cmdSet *bool) error {
	cfg := &l.Image.Config
	switch s.Op {
	case "MAINTAINER":
		l.Image.Author = s.Args[0]
	case "ONBUILD":
		l.OnBuild = append(l.OnBuild, s.Args[0])
	case "HEALTHCHECK":
		l.Health = s.Health
	case "ENV":
		for _, pair := range s.Args {
			key, _, _ := strings.Cut(pair, "=")
			found := false
			for i, v := range cfg.Env {
				if strings.HasPrefix(v, key+"=") {
					cfg.Env[i] = pair
					found = true
				}
			}
			if !found {
				cfg.Env = append(cfg.Env, pair)
			}
		}
	case "CMD":
		cfg.Cmd = s.Args
		*cmdSet = true
	case "ENTRYPOINT":
		cfg.Entrypoint = s.Args
		if !*cmdSet {
			cfg.Cmd = nil
		}
	case "USER":
		cfg.User = s.Args[0]
	case "SHELL":
		l.Shell = s.Args
	case "STOPSIGNAL":
		cfg.StopSignal = s.Args[0]
	case "LABEL":
		if cfg.Labels == nil {
			cfg.Labels = map[string]string{}
		}
		for _, pair := range s.Args {
			k, v, _ := strings.Cut(pair, "=")
			cfg.Labels[k] = v
		}
	case "VOLUME":
		if cfg.Volumes == nil {
			cfg.Volumes = map[string]struct{}{}
		}
		for _, p := range s.Args {
			if !path.IsAbs(p) {
				return fmt.Errorf("expected absolute volume path %q", p)
			}
			cfg.Volumes[path.Clean(p)] = struct{}{}
		}
	case "EXPOSE":
		if cfg.ExposedPorts == nil {
			cfg.ExposedPorts = map[string]struct{}{}
		}
		for _, port := range s.Args {
			span, proto, ok := strings.Cut(strings.ToLower(port), "/")
			if !ok {
				proto = "tcp"
			}
			start, end, ranged := strings.Cut(span, "-")
			lo, err := strconv.ParseUint(start, 10, 16)
			hi := lo
			if err == nil && ranged {
				hi, err = strconv.ParseUint(end, 10, 16)
			}
			if err != nil || lo == 0 || hi < lo || proto != "tcp" && proto != "udp" && proto != "sctp" {
				return fmt.Errorf("invalid port %q", port)
			}
			for i := lo; i <= hi; i++ {
				cfg.ExposedPorts[fmt.Sprintf("%d/%s", i, proto)] = struct{}{}
			}
		}
	default:
		return fmt.Errorf("unsupported operation")
	}
	return nil
}
