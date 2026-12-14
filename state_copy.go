package agent

// Clone returns a detached copy of the persisted transaction data. Store
// adapters may use it to implement defensive copies without JSON round-trips.
// Non-persisted host plugins retain their interface identity, as in Store.Load.
func (s State) Clone() State { return cloneState(s) }

// Clone returns a detached copy of this recorded boundary. It does not inspect,
// acknowledge, resume, or change the live Run.
func (b Boundary) Clone() Boundary {
	b.Run = cloneRun(b.Run)
	return b
}
