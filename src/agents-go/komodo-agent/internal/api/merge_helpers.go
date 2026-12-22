package api

import (
	"cloudiff.local/agents/komodo-agent/internal/authz"
	"cloudiff.local/agents/komodo-agent/internal/dockerops"
)

func (s *Server) dockerOpsFor() dockerops.DockerOps {
	if s.dockerOps != nil {
		return s.dockerOps
	}
	ops, err := dockerops.NewHost(dockerops.HostOptions{
		Runner: s.host,
		Policy: dockerops.DefaultPolicy(),
		Logger: s.log,
	})
	if err != nil {
		return nil
	}
	s.dockerOps = ops
	return ops
}

func (s *Server) authzFor() authz.AuthzSyncer {
	if s.authzSync != nil {
		return s.authzSync
	}
	return authz.New(s.host, s.authzHelper)
}
