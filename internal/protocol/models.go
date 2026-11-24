package protocol

import "encoding/json"

type modelList struct {
	Object string       `json:"object"`
	Data   []modelEntry `json:"data"`
}

type modelEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// ModelList returns the /v1/models response for the given public model ids. It is built once at
// start (and on config reload), not per request.
func ModelList(ids []string, created int64, ownedBy string) []byte {
	l := modelList{Object: "list", Data: make([]modelEntry, 0, len(ids))}
	for _, id := range ids {
		l.Data = append(l.Data, modelEntry{ID: id, Object: "model", Created: created, OwnedBy: ownedBy})
	}
	b, _ := json.Marshal(l)
	return b
}
