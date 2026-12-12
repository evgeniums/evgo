package connection_log

const (
	StorageNone = "none"
	StorageDb   = "db"
)

type TrackerConfig struct {
	// STORAGE is where records are kept: "none" or "db".
	STORAGE string `default:"none" validate:"oneof=none db" vmessage:"Storage of the connection log must be none or db"`
	// INSTANCE_ID names this server process in the records, so that after a restart it can end the records it left open.
	// It must differ between the nodes of a cluster. A random one is made when it is empty.
	INSTANCE_ID string `validate:"omitempty,max=64"`
	// MERGE_WINDOW_SECONDS is how long after the last stream closed a new one still belongs to the same record.
	MERGE_WINDOW_SECONDS int `default:"300" validate:"gt=0"`
	// IDLE_TIMEOUT_SECONDS ends a record that only had requests, this long after the last one.
	IDLE_TIMEOUT_SECONDS int `default:"300" validate:"gt=0"`
	// UPDATE_PERIOD_SECONDS is how often the last activity of an open record is stored at most.
	UPDATE_PERIOD_SECONDS int `default:"300" validate:"gt=0"`
	TICK_SECONDS          int `default:"30" validate:"gt=0"`
	// RETENTION_DAYS is how long records are kept; 0 keeps them for ever.
	RETENTION_DAYS int `default:"90" validate:"gte=0"`
	// CLONE_OVERLAP_SECONDS is how long a login must be connected from two places at once to be warned of; 0 turns the
	// warning off.
	CLONE_OVERLAP_SECONDS int `default:"600" validate:"gte=0"`
	// MAX_ENTRIES bounds the records held in memory. Connections over it are not logged.
	MAX_ENTRIES          int `default:"100000" validate:"gt=0"`
	SWEEP_PERIOD_SECONDS int `default:"3600" validate:"gt=0"`
}
