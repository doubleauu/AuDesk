//go:build windows

package ipc

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"audesk/host/syswin"
	"audesk/protocol"
)

type PanelDevice struct {
	protocol.ClientSummary
	VPSAuthorization string `json:"vps_authorization"`
}

type DeviceList struct {
	Devices      []PanelDevice `json:"devices"`
	ApolloSource string        `json:"apollo_source"`
	VPSSource    string        `json:"vps_source"`
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	sandbox := s.agent.Snapshot().SandboxMode
	var auth []protocol.ClientSummary
	vpsSource := "not_enrolled"
	if s.agent.Config().IsEnrolled() {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		var err error
		auth, err = s.agent.ListClients(ctx)
		cancel()
		vpsSource = "ready"
		if err != nil {
			vpsSource = "unavailable"
		}
	}
	apolloSource := "disabled"
	var pairings []syswin.ApolloPairing
	if !sandbox {
		var err error
		pairings, err = syswin.ReadApolloPairings(syswin.ApolloInstallDir())
		apolloSource = "ready"
		if err != nil {
			apolloSource = "unavailable"
		}
	}
	writeJSON(w, http.StatusOK, DeviceList{
		Devices:      mergeDevices(auth, pairings, apolloSource, vpsSource),
		ApolloSource: apolloSource,
		VPSSource:    vpsSource,
	})
}

func mergeDevices(auth []protocol.ClientSummary, pairings []syswin.ApolloPairing, apolloSource, vpsSource string) []PanelDevice {
	devices := make([]PanelDevice, 0, len(auth)+len(pairings))
	positions := make(map[string]int, len(auth)+len(pairings))
	for _, authorized := range auth {
		fingerprint := strings.ToLower(authorized.ClientCertSHA256)
		authorized.ApolloPairing = "unknown"
		if apolloSource == "ready" {
			authorized.ApolloPairing = "unpaired"
		}
		positions[fingerprint] = len(devices)
		devices = append(devices, PanelDevice{ClientSummary: authorized, VPSAuthorization: "authorized"})
	}
	seenNames := make(map[string]string, len(pairings))
	for _, pairing := range pairings {
		pos, exists := positions[pairing.Fingerprint]
		if !exists {
			vpsAuthorization := "none"
			if vpsSource == "unavailable" {
				vpsAuthorization = "unknown"
			}
			pos = len(devices)
			positions[pairing.Fingerprint] = pos
			devices = append(devices, PanelDevice{
				ClientSummary:    protocol.ClientSummary{ClientCertSHA256: pairing.Fingerprint},
				VPSAuthorization: vpsAuthorization,
			})
		}
		row := &devices[pos]
		row.ApolloPairing = "paired"
		if previous := seenNames[pairing.Fingerprint]; pairing.Name != "" && (previous == "" || pairing.Name < previous) {
			seenNames[pairing.Fingerprint] = pairing.Name
			row.DeviceName = pairing.Name
		}
	}
	sort.SliceStable(devices, func(i, j int) bool {
		if devices[i].PairedAt != devices[j].PairedAt {
			return devices[i].PairedAt > devices[j].PairedAt
		}
		if devices[i].DeviceName != devices[j].DeviceName {
			return devices[i].DeviceName < devices[j].DeviceName
		}
		return devices[i].ClientCertSHA256 < devices[j].ClientCertSHA256
	})
	return devices
}

func (c *Client) ListDevices(ctx context.Context) (DeviceList, error) {
	var result DeviceList
	err := c.Do(ctx, http.MethodGet, "/devices", nil, &result)
	return result, err
}
