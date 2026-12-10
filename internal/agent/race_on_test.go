//go:build race

package agent

// raceEnabled: under -race sync.Pool drops a share of Put values on purpose, so allocation thresholds do not hold.
const raceEnabled = true
