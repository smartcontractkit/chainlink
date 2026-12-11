package config

type Config struct {
	// CronSchedule fires the scheduling run once, about a minute after deploy.
	CronSchedule string `json:"cronSchedule"`
	// Mode is "mark_success" or "cancel", how the schedule is stopped.
	Mode string `json:"mode"`
	// StopAfter is the fire number that stops the schedule.
	StopAfter uint64 `json:"stopAfter"`
}
