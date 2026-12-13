package compilejobs

import "time"

func (s *Service) subscribe(key string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.notifyMu.Lock()
	if s.watchers == nil {
		s.watchers = make(map[string]map[chan struct{}]struct{})
	}
	group := s.watchers[key]
	if group == nil {
		group = make(map[chan struct{}]struct{})
		s.watchers[key] = group
	}
	group[ch] = struct{}{}
	s.notifyMu.Unlock()

	return ch, func() {
		s.notifyMu.Lock()
		if group := s.watchers[key]; group != nil {
			delete(group, ch)
			if len(group) == 0 {
				delete(s.watchers, key)
			}
		}
		s.notifyMu.Unlock()
	}
}

func (s *Service) notify(key string) {
	s.notifyMu.Lock()
	for ch := range s.watchers[key] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	s.notifyMu.Unlock()
}

func nextPollInterval(current, maximum time.Duration) time.Duration {
	if current <= 0 {
		return maximum
	}
	return min(current*2, maximum)
}
