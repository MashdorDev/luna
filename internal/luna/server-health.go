package luna

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

// The assistant's read-only view of dorserver: container states and disk use.
// It reads the docker socket Luna already mounts for its containers widget, with
// GET /containers/json only, so it grants nothing that widget did not have.

type serverHealthMount struct {
	Label string `json:"label"`
	Path  string `json:"-"`
}

// Inside the container, / sits on the docker image (/var/lib/docker on the host)
// and /app/cache is a bind mount from the array (/mnt/user).
var serverHealthMounts = []serverHealthMount{
	{Label: "array /mnt/user", Path: "/app/cache"},
	{Label: "docker /var/lib/docker", Path: "/"},
}

type serverHealthContainer struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Status string `json:"status"`
}

type serverHealthDisk struct {
	Label   string  `json:"label"`
	UsedGB  float64 `json:"used_gb"`
	TotalGB float64 `json:"total_gb"`
	Percent float64 `json:"percent"`
}

func newServerHealthHandlerFromEnv() http.Handler {
	token := os.Getenv("LUNA_MAIL_API_TOKEN")
	if token == "" {
		return nil
	}
	return newServerHealthHandler(token, "/var/run/docker.sock", serverHealthMounts)
}

func newServerHealthHandler(token, socket string, mounts []serverHealthMount) http.Handler {
	return mailAuth(token, func(w http.ResponseWriter, r *http.Request) {
		out := struct {
			Containers []serverHealthContainer `json:"containers"`
			Disks      []serverHealthDisk      `json:"disks"`
			Errors     []string                `json:"errors"`
		}{Containers: []serverHealthContainer{}, Disks: []serverHealthDisk{}, Errors: []string{}}

		containers, err := fetchServerHealthContainers(r.Context(), socket)
		if err != nil {
			out.Errors = append(out.Errors, "containers: "+err.Error())
		}
		out.Containers = append(out.Containers, containers...)

		for _, m := range mounts {
			usage, err := disk.Usage(m.Path)
			if err != nil {
				out.Errors = append(out.Errors, fmt.Sprintf("disk %s: %v", m.Label, err))
				continue
			}
			const gb = 1 << 30
			out.Disks = append(out.Disks, serverHealthDisk{
				Label:   m.Label,
				UsedGB:  float64(usage.Used*10/gb) / 10,
				TotalGB: float64(usage.Total*10/gb) / 10,
				Percent: float64(int(usage.UsedPercent*10)) / 10,
			})
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(out)
	})
}

func fetchServerHealthContainers(ctx context.Context, socket string) ([]serverHealthContainer, error) {
	client, hostname, err := newDockerClient(socket)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+hostname+"/containers/json?all=true", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker socket: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker answered %s", resp.Status)
	}
	var raw []dockerContainerJsonResponse
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decoding docker response: %w", err)
	}
	list := make([]serverHealthContainer, 0, len(raw))
	for _, c := range raw {
		name := strings.TrimLeft(itemAtIndexOrDefault(c.Names, 0, ""), "/")
		if name == "" {
			continue
		}
		list = append(list, serverHealthContainer{Name: name, State: c.State, Status: c.Status})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}
