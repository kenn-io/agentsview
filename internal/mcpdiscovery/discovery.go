// Package mcpdiscovery publishes the local HTTP MCP listener for CLI clients.
package mcpdiscovery

import (
	"path/filepath"

	"go.kenn.io/kit/agentmcp"
)

type Endpoint = agentmcp.Listener

func store(directory string) agentmcp.ListenerStore {
	return agentmcp.ListenerStore{Dir: directory, Service: "agentsview-mcp"}
}

func Publish(directory, address, token, backendURL string) (func() error, error) {
	return store(directory).Publish(address, token, backendURL)
}

func List(directory string) ([]Endpoint, error) {
	directory, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	return store(directory).List()
}
