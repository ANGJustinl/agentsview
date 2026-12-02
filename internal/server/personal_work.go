package server

import "context"

type frictionTask struct {
	cancel  context.CancelFunc
	summary bool
}

func (s *Server) beginFrictionWork(parent context.Context, summary bool) (context.Context, func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.cfg.PageEnabled("friction") || summary && !s.cfg.PageEnabled("recall") {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	if s.frictionWork == nil {
		s.frictionWork = make(map[chan struct{}]frictionTask)
	}
	s.frictionWork[done] = frictionTask{cancel: cancel, summary: summary}
	return ctx, func() {
		cancel()
		s.mu.Lock()
		delete(s.frictionWork, done)
		close(done)
		s.mu.Unlock()
	}, true
}

func (s *Server) drainFrictionWork() {
	s.mu.Lock()
	pending := make([]chan struct{}, 0, len(s.frictionWork))
	for done, task := range s.frictionWork {
		if !s.cfg.PageEnabled("friction") || task.summary && !s.cfg.PageEnabled("recall") {
			task.cancel()
			pending = append(pending, done)
		}
	}
	s.mu.Unlock()
	for _, done := range pending {
		<-done
	}
}

func (s *Server) GuardFrictionJob(run func(context.Context) error) func(context.Context) error {
	return func(parent context.Context) error {
		ctx, finish, ok := s.beginFrictionWork(parent, false)
		if !ok {
			return nil
		}
		defer finish()
		return run(ctx)
	}
}
