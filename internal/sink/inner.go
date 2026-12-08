package sink

// Unwrap is the sink the ledger sits in front of, for a caller that needs
// what only that sink can do, such as a migration dropping a table.
func (u *Unchanged) Unwrap() Sink { return u.inner }

// Filtered is the write ledger's filter behind whatever wraps s, nil when s
// has none: what a caller asks how many points the ledger held back.
func Filtered(s Sink) *Unchanged {
	for {
		if u, ok := s.(*Unchanged); ok {
			return u
		}
		w, ok := s.(interface{ Unwrap() Sink })
		if !ok {
			return nil
		}
		s = w.Unwrap()
	}
}

// Inner is the sink behind any ledger, or Settle, wrapped around it.
func Inner(s Sink) Sink {
	for {
		u, ok := s.(interface{ Unwrap() Sink })
		if !ok {
			return s
		}
		s = u.Unwrap()
	}
}
