package wire

// AutoRepairPolicy controls each disruptive stage. A missing policy uses
// the behavior of settings saved by older versions.
type AutoRepairPolicy struct {
	Failover bool `json:"failover"`
	Restart  bool `json:"restart"`
	Reissue  bool `json:"reissue"`
	Failback bool `json:"failback"`
}

func DefaultAutoRepairPolicy() AutoRepairPolicy {
	return AutoRepairPolicy{Failover: true, Restart: true, Reissue: true, Failback: true}
}
