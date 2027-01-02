package kept

import "errors"

// PartsOption controls how a parts file is reused.
type PartsOption int

// AcrossBuilds requires callers to version the row format and its meaning.
const AcrossBuilds PartsOption = 1

// Part retains one source's contribution and version.
type Part[T any] struct {
	ID, Fingerprint string
	Group           string
	Present         bool
	Value           T
}

func LoadParts[T any](disk *Disk, slot, version string, options ...PartsOption) map[string]Part[T] {
	parts := map[string]Part[T]{}
	if data, ok := disk.get(slot, version, options); ok {
		if rows, ok := DecodeRows[Part[T]](data); ok {
			for _, row := range rows {
				parts[row.ID] = row
			}
		}
	}
	return parts
}

func StaleParts[T any](parts map[string]Part[T], versions map[string]string) map[string]bool {
	changed := map[string]bool{}
	for id, version := range versions {
		part, ok := parts[id]
		if !ok || version == "" || version != part.Fingerprint {
			changed[id] = true
		}
	}
	for id := range parts {
		if _, ok := versions[id]; !ok {
			changed[id] = true
		}
	}
	return changed
}

// SaveParts reports whether the estimated or encoded size exceeded the file limit.
func SaveParts[T any](disk *Disk, slot, version string, rows []Part[T], size func(T) int64, options ...PartsOption) (tooLarge bool) {
	data, err := EncodeRows(rows, 128<<20, func(part Part[T]) int64 {
		return int64(len(part.ID)+len(part.Fingerprint)+len(part.Group)) + size(part.Value)
	})
	if err != nil {
		return errors.Is(err, errSelectionTooLarge)
	}
	_, tooLarge = disk.put(slot, version, data, options)
	return tooLarge
}
