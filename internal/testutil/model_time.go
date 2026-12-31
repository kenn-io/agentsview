package testutil

import "fmt"

// ModelTimeChats gives alpha one minute in mixed and three in alpha.
func ModelTimeChats() map[string][]ModelTimeMessage {
	chats := make(map[string][]ModelTimeMessage)
	for id, minutes := range map[string][]int{"mixed": {0, 1, 2, 7}, "alpha": {0, 3}} {
		for i, minute := range minutes {
			msg := ModelTimeMessage{Timestamp: fmt.Sprintf("2024-06-01T09:%02d:00Z", minute), Role: "user"}
			if i%2 == 1 {
				msg.Role, msg.Model, msg.Output = "assistant", "alpha", minute
				if i == 3 {
					msg.Model = "beta"
				}
			}
			chats[id] = append(chats[id], msg)
		}
	}
	return chats
}

type ModelTimeMessage struct {
	Timestamp, Role, Model string
	Output                 int
}
