package kept

// Part retains one source's contribution and version.
type Part[T any] struct {
	ID, Fingerprint string
	Group           string
	Present         bool
	Value           T
}

func LoadParts[T any](disk *Disk, slot, version string) map[string]Part[T] {
	parts := map[string]Part[T]{}
	if data, ok := disk.Get(slot, version); ok {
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

func SaveParts[T any](disk *Disk, slot, version string, rows []Part[T], size func(T) int64) {
	if data, err := EncodeRows(rows, 128<<20, func(part Part[T]) int64 {
		return int64(len(part.ID)+len(part.Fingerprint)+len(part.Group)) + size(part.Value)
	}); err == nil {
		disk.Put(slot, version, data)
	}
}

// UpdateParts merges filled parts into the saved slot atomically. Saved parts
// whose fingerprint differs from versions, or whose id is in gone, are dropped;
// the remaining saved parts, including ones outside versions that another window filled, are kept,
// and filled parts replace any saved part with the same id. It writes only
// when something was filled or dropped.
func UpdateParts[T any](disk *Disk, slot, version string, versions map[string]string, gone map[string]bool, filled []Part[T], size func(T) int64) {
	disk.Update(slot, version, func(data []byte, ok bool) ([]byte, bool) {
		merged := map[string]Part[T]{}
		dropped := false
		if ok {
			if rows, decoded := DecodeRows[Part[T]](data); decoded {
				for _, row := range rows {
					if fingerprint, current := versions[row.ID]; gone[row.ID] || current && (fingerprint == "" || fingerprint != row.Fingerprint) {
						dropped = true
						continue
					}
					merged[row.ID] = row
				}
			}
		}
		if len(filled) == 0 && !dropped {
			return nil, false
		}
		for _, p := range filled {
			merged[p.ID] = p
		}
		rows := make([]Part[T], 0, len(merged))
		for _, p := range merged {
			rows = append(rows, p)
		}
		out, err := EncodeRows(rows, 128<<20, func(part Part[T]) int64 {
			return int64(len(part.ID)+len(part.Fingerprint)+len(part.Group)) + size(part.Value)
		})
		return out, err == nil
	})
}
