//go:build windows

package syswin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var ErrApolloLoginRequired = errors.New("sign in to the local Apollo management API")

type ApolloWebSession struct {
	mu                  sync.Mutex
	session             *apolloSession
	sessionPath         string
	rejected            bool
	credentialsRejected bool
	nextRetry           time.Time
}

type apolloOrigin struct {
	Port        uint16 `json:"port"`
	Fingerprint string `json:"fingerprint"`
}

type apolloSession struct {
	Origin    apolloOrigin `json:"origin"`
	Token     string       `json:"token"`
	ExpiresAt time.Time    `json:"expires_at"`
	Username  string       `json:"username,omitempty"`
	Password  string       `json:"password,omitempty"`
	Engine    int64        `json:"engine,omitempty"`
}

type apolloWebClient struct {
	UUID      string `json:"uuid"`
	Connected *bool  `json:"connected"`
}

type apolloClientList struct {
	Status  bool              `json:"status"`
	Clients []apolloWebClient `json:"named_certs"`
}

func (s *ApolloWebSession) SignedIn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session != nil && !s.rejected && time.Now().Before(s.session.ExpiresAt)
}

func (s *ApolloWebSession) HasSavedCredentials() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session != nil && !s.credentialsRejected && s.session.Username != "" && s.session.Password != ""
}

func (s *ApolloWebSession) SignOut() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clearSession()
}

// Restore does not log in. It reuses the exact session Apollo issued, so a
// service restart cannot replace a login that is open in a browser.
func (s *ApolloWebSession) Restore(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessionPath = path
	if path == "" {
		return nil
	}
	session, err := readApolloSession(path)
	if err != nil {
		return err
	}
	s.session = session
	return nil
}

func (s *ApolloWebSession) SignIn(ctx context.Context, username, password string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	origin, err := localApolloOrigin()
	if err != nil {
		return err
	}
	engine := apolloEngineStarted()
	if username == "" && password == "" {
		return s.reconnectLocked(ctx, origin, engine)
	}
	if username == "" || password == "" || len(username) > 256 || len(password) > 1024 {
		return errors.New("enter a valid Apollo username and password")
	}
	return s.signInLocked(ctx, origin, engine, username, password)
}

// ReconnectAfterRestart only submits a background login after the verified
// Apollo engine changes. A browser login on the same engine can take over
// without provoking a competing login from every dashboard refresh.
func (s *ApolloWebSession) ReconnectAfterRestart(ctx context.Context) {
	if !s.HasSavedCredentials() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session == nil || s.credentialsRejected || time.Now().Before(s.nextRetry) {
		return
	}
	engine := apolloEngineStarted()
	if !apolloEngineChanged(s.session.Engine, engine) {
		return
	}
	origin, err := localApolloOrigin()
	if err != nil {
		return
	}
	s.nextRetry = time.Now().Add(15 * time.Second)
	_ = s.reconnectLocked(ctx, origin, engine)
}

func apolloEngineChanged(previous int64, current time.Time) bool {
	return previous != 0 && !current.IsZero() && previous != current.UnixNano()
}

func (s *ApolloWebSession) reconnectLocked(ctx context.Context, origin apolloOrigin, engine time.Time) error {
	session := s.session
	if session == nil || s.credentialsRejected || session.Username == "" || session.Password == "" || origin != session.Origin {
		s.credentialsRejected = true
		return ErrApolloLoginRequired
	}
	err := s.signInLocked(ctx, origin, engine, session.Username, session.Password)
	if errors.Is(err, ErrApolloLoginRequired) {
		s.credentialsRejected = true
		s.rejected = true
	}
	return err
}

func (s *ApolloWebSession) signInLocked(ctx context.Context, origin apolloOrigin, engine time.Time, username, password string) error {
	if engine.IsZero() {
		return errors.New("could not verify the running Apollo process")
	}
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	defer clear(body)
	response, err := callApolloWeb(ctx, origin, http.MethodPost, "/api/login", body, nil)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	for _, cookie := range response.Cookies() {
		if cookie.Name == "auth" && cookie.Secure && cookie.MaxAge > 0 && validApolloSessionToken(cookie.Value) {
			lifetime := time.Duration(min(cookie.MaxAge, 30*24*60*60)) * time.Second
			session := apolloSession{Origin: origin, Token: cookie.Value, ExpiresAt: time.Now().Add(lifetime),
				Username: username, Password: password, Engine: engine.UnixNano()}
			if s.sessionPath != "" {
				if err := saveApolloSession(s.sessionPath, session); err != nil {
					s.rejected = true
					return errors.New("could not securely save the Apollo management session")
				}
			}
			s.session = &session
			s.rejected = false
			s.credentialsRejected = false
			s.nextRetry = time.Time{}
			return nil
		}
	}
	return errors.New("Apollo did not return a valid management session")
}

func (s *ApolloWebSession) request(ctx context.Context, method, path string, body []byte, out any) error {
	s.mu.Lock()
	session := s.session
	rejected := s.rejected
	s.mu.Unlock()
	if session == nil || rejected || !time.Now().Before(session.ExpiresAt) {
		return ErrApolloLoginRequired
	}
	origin, err := localApolloOrigin()
	if err != nil {
		return err
	}
	if origin != session.Origin {
		err = ErrApolloLoginRequired
	}
	var response *http.Response
	if err == nil {
		response, err = callApolloWeb(ctx, origin, method, path, body, &http.Cookie{Name: "auth", Value: session.Token})
	}
	if errors.Is(err, ErrApolloLoginRequired) {
		s.mu.Lock()
		if s.session == session {
			s.rejected = true
			s.credentialsRejected = s.credentialsRejected || origin != session.Origin
		}
		s.mu.Unlock()
	}
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if err := json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(out); err != nil {
		return errors.New("Apollo returned an unreadable management response")
	}
	return nil
}

func localApolloOrigin() (apolloOrigin, error) {
	dir := ApolloInstallDir()
	fingerprint, err := ReadApolloCertFingerprint(dir, false)
	if err != nil {
		return apolloOrigin{}, errors.New("could not read the local Apollo public certificate")
	}
	return apolloOrigin{Port: uint16(ApolloHTTPPort(dir) + 1), Fingerprint: fingerprint}, nil
}

func (s *ApolloWebSession) listClients(ctx context.Context) ([]apolloWebClient, error) {
	var result apolloClientList
	err := s.request(ctx, http.MethodGet, "/api/clients/list", nil, &result)
	if err != nil {
		return nil, err
	}
	if !result.Status || result.Clients == nil {
		return nil, errors.New("Apollo did not confirm its client list")
	}
	for _, client := range result.Clients {
		if client.Connected == nil || client.UUID == "" {
			return nil, errors.New("Apollo did not confirm its client state")
		}
	}
	return result.Clients, nil
}

func (s *ApolloWebSession) ConnectedClients(ctx context.Context) (int, error) {
	clients, err := s.listClients(ctx)
	if err != nil {
		return 0, err
	}
	var active int
	for _, client := range clients {
		if *client.Connected {
			active++
		}
	}
	return active, nil
}

// ConnectedClientFingerprints joins Apollo's live connected UUIDs to local
// installed client certificate fingerprints. When the local pairing index and
// live client set disagree, exact is false so callers never guess identity.
func (s *ApolloWebSession) ConnectedClientFingerprints(ctx context.Context) (map[string]string, bool, error) {
	clients, err := s.listClients(ctx)
	if err != nil {
		return nil, false, err
	}
	live := make(map[string]bool, len(clients))
	connectedUUID := make(map[string]bool, len(clients))
	for _, client := range clients {
		live[client.UUID] = true
		if client.Connected != nil && *client.Connected {
			connectedUUID[client.UUID] = true
		}
	}
	index, err := apolloPairingIndex(ApolloInstallDir())
	if err != nil {
		return nil, false, err
	}
	if !sameClientPairs(index, live) {
		return nil, false, nil
	}
	out := make(map[string]string)
	for fp, ids := range index {
		for _, id := range ids {
			if connectedUUID[id] {
				out[strings.ToLower(fp)] = id
				break
			}
		}
	}
	return out, true, nil
}

func (s *ApolloWebSession) DriverState(ctx context.Context) (string, error) {
	var result struct {
		Status bool `json:"status"`
		Driver *int `json:"vdisplayStatus"`
	}
	err := s.request(ctx, http.MethodGet, "/api/config", nil, &result)
	if err != nil {
		return "unknown", err
	}
	if !result.Status || result.Driver == nil {
		return "unknown", errors.New("Apollo did not report virtual display status")
	}
	switch *result.Driver {
	case 0:
		return "ready", nil
	case -1:
		return "failed", nil
	case -2:
		return "incompatible", nil
	case -3:
		return "watchdog_failed", nil
	default:
		return "unknown", nil
	}
}

// ClientPairs joins installed certificate fingerprints to the live UUID list.
// A persisted UUID absent from the live list is treated as unknown for that
// fingerprint rather than as evidence of revocation.
func (s *ApolloWebSession) ClientPairs(ctx context.Context, fingerprints []string) (map[string]string, error) {
	clients, err := s.listClients(ctx)
	if err != nil {
		return nil, err
	}
	live := make(map[string]bool, len(clients))
	for _, client := range clients {
		live[client.UUID] = true
	}
	index, err := apolloPairingIndex(ApolloInstallDir())
	if err != nil {
		return nil, err
	}
	result := make(map[string]string, len(fingerprints))
	// An unknown live client can have any certificate; never treat an
	// unmatched fingerprint as absent when the snapshots disagree.
	indexMatchesLive := sameClientPairs(index, live)
	for _, fingerprint := range fingerprints {
		ids := index[strings.ToLower(fingerprint)]
		result[fingerprint] = "unknown"
		if len(ids) == 0 && indexMatchesLive {
			result[fingerprint] = "unpaired"
		}
		for _, id := range ids {
			if live[id] {
				result[fingerprint] = "paired"
				break
			}
		}
	}
	return result, nil
}

func sameClientPairs(certificates map[string][]string, clients map[string]bool) bool {
	known := make(map[string]bool)
	for _, ids := range certificates {
		for _, id := range ids {
			if !clients[id] {
				return false
			}
			known[id] = true
		}
	}
	return len(known) == len(clients)
}

// RevokeClient removes the exact matched Apollo pairing before control-plane
// revocation. If either service fails, the still-visible row can be retried.
func (s *ApolloWebSession) RevokeClient(ctx context.Context, fingerprint string) error {
	clients, err := s.listClients(ctx)
	if err != nil {
		return err
	}
	live := make(map[string]bool, len(clients))
	for _, client := range clients {
		live[client.UUID] = true
	}
	index, err := apolloPairingIndex(ApolloInstallDir())
	if err != nil {
		return err
	}
	if !sameClientPairs(index, live) {
		return errors.New("could not verify that the Apollo device identity matches its certificate")
	}
	ids := index[strings.ToLower(fingerprint)]
	for _, id := range ids {
		body, _ := json.Marshal(map[string]string{"uuid": id})
		var result struct {
			Status bool `json:"status"`
		}
		err := s.request(ctx, http.MethodPost, "/api/clients/unpair", body, &result)
		if err != nil {
			return err
		}
		if !result.Status {
			return errors.New("Apollo did not confirm that the pairing was removed")
		}
	}
	if len(ids) == 0 {
		return nil
	}
	pairs, err := s.ClientPairs(ctx, []string{fingerprint})
	if err != nil || pairs[fingerprint] != "unpaired" {
		return errors.New("Apollo pairing removal could not be verified")
	}
	return nil
}

func callApolloWeb(ctx context.Context, origin apolloOrigin, method, path string, body []byte, cookie *http.Cookie) (*http.Response, error) {
	port := origin.Port
	owner, err := apolloLoopbackListenerPID(port)
	if err != nil {
		return nil, errors.New("could not verify the local Apollo management listener")
	}
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext:       (&net.Dialer{Timeout: 800 * time.Millisecond}).DialContext,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			// Apollo uses a self-signed certificate. Its public leaf is
			// pinned to the certificate from the local configuration.
			InsecureSkipVerify: true,
			VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) != 0 {
					sum := sha256.Sum256(state.PeerCertificates[0].Raw)
					if hex.EncodeToString(sum[:]) == origin.Fingerprint {
						if current, err := apolloLoopbackListenerPID(port); err == nil && owner == current {
							return nil
						}
					}
				}
				return errors.New("Apollo management TLS identity did not match")
			},
		},
	}
	client := &http.Client{
		Transport: transport, Timeout: 1500 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(ctx, method, "https://127.0.0.1:"+strconv.Itoa(int(port))+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		request.AddCookie(cookie)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, errors.New("local Apollo management connection failed")
	}
	if response.StatusCode == http.StatusOK {
		return response, nil
	}
	response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTemporaryRedirect, http.StatusFound:
		return nil, ErrApolloLoginRequired
	default:
		return nil, errors.New("local Apollo management request failed")
	}
}

func apolloServiceEnginePID(servicePID uint32) (uint32, error) {
	if servicePID == 0 {
		return 0, errors.New("Apollo service process is unknown")
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	expected := filepath.Clean(filepath.Join(ApolloInstallDir(), "sunshine.exe"))
	var engine uint32
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if (entry.ParentProcessID != servicePID && entry.ProcessID != servicePID) ||
			!strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), "sunshine.exe") {
			continue
		}
		handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, entry.ProcessID)
		if err != nil {
			return 0, err
		}
		buffer := make([]uint16, 32768)
		size := uint32(len(buffer))
		err = windows.QueryFullProcessImageName(handle, 0, &buffer[0], &size)
		windows.CloseHandle(handle)
		if err != nil {
			return 0, err
		}
		if strings.EqualFold(filepath.Clean(windows.UTF16ToString(buffer[:size])), expected) {
			if engine != 0 {
				return 0, errors.New("ambiguous Apollo service engine")
			}
			engine = entry.ProcessID
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) || engine == 0 {
		return 0, errors.New("could not identify the Apollo service engine")
	}
	return engine, nil
}
