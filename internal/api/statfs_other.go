//go:build !linux && !darwin

package api

func statFSUsage(_ string) (fsUsageSample, bool) {
	return fsUsageSample{}, false
}
