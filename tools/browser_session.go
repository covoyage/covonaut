package tools

import (
	"context"
	"fmt"
	"github.com/covoyage/covonaut/pkg/util"
	"math/rand"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/covoyage/covonaut/tools/browser_providers"
)

var privateIPBlocks []*net.IPNet

func init() {
	for _, cidr := range []string{
		"127.0.0.0/8",
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"169.254.0.0/16",
		"0.0.0.0/8",
		"100.64.0.0/10",
		"192.0.0.0/24",
		"198.18.0.0/15",
		"240.0.0.0/4",
		"::/128",
		"::1/128",
		"fc00::/7",
		"fe80::/10",
		"2001::/32",
		"2002::/16",
		"64:ff9b::/96",
		"64:ff9b:1::/48",
	} {
		_, block, err := net.ParseCIDR(cidr)
		if err == nil {
			privateIPBlocks = append(privateIPBlocks, block)
		}
	}
}

func isPrivateIP(ip net.IP) bool {
	for _, block := range privateIPBlocks {
		if block.Contains(ip) {
			return true
		}
	}
	return false
}

func isMetadataEndpoint(host string) bool {
	lower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if lower == "169.254.169.254" ||
		lower == "100.100.100.200" ||
		lower == "metadata.google.internal" ||
		lower == "metadata.goog" ||
		lower == "metadata.azure.com" ||
		lower == "169.254.170.2" ||
		strings.HasSuffix(lower, ".internal") {
		return true
	}
	if addr, ok := util.ParseIPOrLegacy(lower); ok {
		return util.IsMetadataIP(addr) || addr.String() == "169.254.170.2"
	}
	return false
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(api[_-]?key|secret[_-]?key|access[_-]?token|auth[_-]?token|password|passwd)=`),
	regexp.MustCompile(`(?i)(sk-[a-zA-Z0-9]{20,})`),
	regexp.MustCompile(`(?i)(ghp_[a-zA-Z0-9]{36})`),
}

func containsSecretInURL(rawURL string) bool {
	for _, re := range secretPatterns {
		if re.MatchString(rawURL) {
			return true
		}
	}
	return false
}

func normalizeBrowserURL(rawURL string) (*url.URL, error) {
	if strings.TrimSpace(rawURL) == "" {
		return nil, fmt.Errorf("URL cannot be empty")
	}
	if !strings.Contains(rawURL, "://") {
		rawURL = "https://" + rawURL
	}
	return url.Parse(rawURL)
}

func validateURL(rawURL string, allowPrivate bool) (*url.URL, error) {
	parsed, err := normalizeBrowserURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("only http/https URLs are allowed, got scheme: %s", parsed.Scheme)
	}

	if containsSecretInURL(rawURL) {
		return nil, fmt.Errorf("URL appears to contain secrets in query parameters")
	}

	host := parsed.Hostname()
	if isMetadataEndpoint(host) {
		return nil, fmt.Errorf("access to cloud metadata endpoints is blocked")
	}

	policy := util.Policy{
		AllowHTTP:    true,
		AllowPrivate: allowPrivate,
		ErrorPrefix:  "browser",
	}
	if err := policy.CheckURL(parsed); err != nil {
		return nil, err
	}

	if !allowPrivate {
		if _, isLit := util.ParseIPOrLegacy(host); !isLit {
			lookupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			addrs, err := net.DefaultResolver.LookupNetIP(lookupCtx, "ip", host)
			cancel()
			if err != nil {
				return nil, fmt.Errorf("browser: DNS resolution failed for %q: %w", host, err)
			}
			for _, addr := range addrs {
				if util.IsMetadataIP(addr) {
					return nil, fmt.Errorf("access to cloud metadata endpoints is blocked")
				}
				if !policy.IsAllowedIP(addr) {
					return nil, fmt.Errorf("browser: DNS resolved to a non-public address (%s)", addr)
				}
			}
		}
	}

	return parsed, nil
}

func IsPrivateURL(rawURL string) bool {
	parsed, err := normalizeBrowserURL(rawURL)
	if err != nil {
		return false
	}
	host := parsed.Hostname()
	if host == "" {
		return false
	}
	if isMetadataEndpoint(host) || util.IsLocalHostname(host) {
		return true
	}
	if addr, ok := util.ParseIPOrLegacy(host); ok {
		return !util.IsPublicIP(addr)
	}
	if ip := net.ParseIP(host); ip != nil {
		return isPrivateIP(ip)
	}
	return false
}

type BrowserSession struct {
	mu             sync.RWMutex
	sessionID      string
	backendType    BrowserBackendType
	cdpURL         string
	cloudProvider  browser_providers.CloudBrowserProvider
	cloudSessionID string
	camofoxClient  *CamofoxClient
	lightpandaProc *LightpandaProcess
	ctx            context.Context
	cancel         context.CancelFunc
	url            string
	title          string
	createdAt      time.Time
	lastActivity   time.Time
	supervisor     *CDPSupervisor
	recorder       *CDPRecorder
	refMapper      *RefMapper
}

type BrowserManager struct {
	mu                     sync.RWMutex
	sessions               map[string]*BrowserSession
	creating               map[string]chan struct{}
	config                 BrowserConfig
	cloudProvider          browser_providers.CloudBrowserProvider
	camofoxClient          *CamofoxClient
	lightpandaMgr          *LightpandaManager
	agentBrowserMgr        *AgentBrowserManager
	fallbackCloudProviders []browser_providers.CloudBrowserProvider
	activeSession          string
	stopCleanup            chan struct{}
	closeOnce              sync.Once
	closed                 bool
}

func NewBrowserManager(cfg *BrowserConfig) *BrowserManager {
	cfg.defaults()

	mgr := &BrowserManager{
		sessions:    make(map[string]*BrowserSession),
		creating:    make(map[string]chan struct{}),
		config:      *cfg,
		stopCleanup: make(chan struct{}),
	}

	backend := DetectBackend(&mgr.config)
	switch backend {
	case BackendBrowserbase:
		mgr.cloudProvider = browser_providers.NewBrowserbaseProvider()
	case BackendBrowserUse:
		mgr.cloudProvider = browser_providers.NewBrowserUseProvider()
	case BackendFirecrawl:
		mgr.cloudProvider = browser_providers.NewFirecrawlProvider()
	case BackendCamofox:
		mgr.camofoxClient = NewCamofoxClient(CamofoxConfig{
			BaseURL:    cfg.CamofoxURL,
			UserID:     os.Getenv("CAMOFOX_USER_ID"),
			SessionKey: os.Getenv("CAMOFOX_SESSION_KEY"),
		})
	case BackendLightpanda:
		mgr.lightpandaMgr = NewLightpandaManager()
	case BackendAgentBrowser:
		mgr.agentBrowserMgr = NewAgentBrowserManager()
	}

	if backend == BackendAgentBrowser {
		return mgr
	}

	if backend == BackendLocal || backend == BackendLightpanda {
		for _, try := range []struct {
			name    string
			factory func() browser_providers.CloudBrowserProvider
		}{
			{"browserbase", func() browser_providers.CloudBrowserProvider { return browser_providers.NewBrowserbaseProvider() }},
			{"browser_use", func() browser_providers.CloudBrowserProvider { return browser_providers.NewBrowserUseProvider() }},
			{"firecrawl", func() browser_providers.CloudBrowserProvider { return browser_providers.NewFirecrawlProvider() }},
		} {
			if try.name == cfg.CloudProvider {
				continue // already the primary provider
			}
			p := try.factory()
			if p != nil && p.IsConfigured() {
				mgr.fallbackCloudProviders = append(mgr.fallbackCloudProviders, p)
			}
		}
	}

	inactivity := cfg.InactivityTimeout
	stopCh := mgr.stopCleanup
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				mgr.CleanupInactiveSessions(inactivity)
			}
		}
	}()

	return mgr
}

func (bm *BrowserManager) hasCloudProvider() bool {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	return bm.cloudProvider != nil
}

func (bm *BrowserManager) Close() {
	bm.closeOnce.Do(func() {
		bm.mu.Lock()
		bm.closed = true
		stopCh := bm.stopCleanup
		bm.mu.Unlock()
		if stopCh != nil {
			close(stopCh)
		}
	})
	bm.CloseAll()
}

func (bm *BrowserManager) GetSession(sessionID string) (*BrowserSession, bool) {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	s, ok := bm.sessions[sessionID]
	return s, ok
}

func (bm *BrowserManager) GetActiveSession(fallbackSessionID string) (*BrowserSession, bool) {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	if bm.activeSession != "" {
		if s, ok := bm.sessions[bm.activeSession]; ok {
			return s, true
		}
	}
	s, ok := bm.sessions[fallbackSessionID]
	return s, ok
}

func (bm *BrowserManager) SetActiveSession(sessionID string) {
	bm.mu.Lock()
	s, ok := bm.sessions[sessionID]
	if ok {
		bm.activeSession = sessionID
	}
	bm.mu.Unlock()
	if ok {
		s.mu.Lock()
		s.lastActivity = time.Now()
		s.mu.Unlock()
	}
}

func (bm *BrowserManager) CreateSession(ctx context.Context, sessionID string, targetURL string) (*BrowserSession, error) {
	for {
		bm.mu.Lock()
		if bm.closed {
			bm.mu.Unlock()
			return nil, fmt.Errorf("browser manager is closed")
		}
		if bm.creating == nil {
			bm.creating = make(map[string]chan struct{})
		}

		backend := DetectBackend(&bm.config)
		effectiveID := sessionID
		if bm.config.AutoLocalForPrivate && bm.cloudProvider != nil && targetURL != "" && IsPrivateURL(targetURL) {
			backend = BackendLocal
			effectiveID = sessionID + "::local"
		}

		if existing, ok := bm.sessions[effectiveID]; ok {
			bm.activeSession = effectiveID
			bm.mu.Unlock()
			existing.mu.Lock()
			existing.lastActivity = time.Now()
			existing.mu.Unlock()
			return existing, nil
		}
		if existing, ok := bm.sessions[sessionID]; ok && effectiveID == sessionID {
			bm.activeSession = sessionID
			bm.mu.Unlock()
			existing.mu.Lock()
			existing.lastActivity = time.Now()
			existing.mu.Unlock()
			return existing, nil
		}
		if ch, busy := bm.creating[effectiveID]; busy {
			bm.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		done := make(chan struct{})
		bm.creating[effectiveID] = done
		fallbacks := append([]browser_providers.CloudBrowserProvider(nil), bm.fallbackCloudProviders...)
		bm.mu.Unlock()

		finishCreating := func() {
			bm.mu.Lock()
			delete(bm.creating, effectiveID)
			bm.mu.Unlock()
			close(done)
		}

		session := &BrowserSession{
			sessionID:    effectiveID,
			backendType:  backend,
			createdAt:    time.Now(),
			lastActivity: time.Now(),
			refMapper:    NewRefMapper(),
		}

		var err error
		switch backend {
		case BackendCDP:
			err = bm.createCDPSession(ctx, session)
		case BackendCamofox:
			err = bm.createCamofoxSession(ctx, session, targetURL)
		case BackendLightpanda:
			err = bm.createLightpandaSession(ctx, session, targetURL)
		case BackendBrowserbase, BackendBrowserUse, BackendFirecrawl:
			err = bm.createCloudSession(ctx, session)
		case BackendAgentBrowser:
			err = bm.createAgentBrowserSession(ctx, session)
		case BackendLocal:
			err = bm.createLocalSession(ctx, session)
		default:
			err = bm.createLocalSession(ctx, session)
		}

		if err != nil {
			bm.cleanupSessionResources(session, true)
			if len(fallbacks) > 0 {
				// Primary backend failed; try cloud providers as fallback.
				for _, fp := range fallbacks {
					providerName := fp.ProviderName()
					fallbackSession := &BrowserSession{
						sessionID:    effectiveID,
						backendType:  BackendBrowserbase,
						createdAt:    time.Now(),
						lastActivity: time.Now(),
						refMapper:    NewRefMapper(),
					}
					fallbackErr := bm.createCloudSessionWithProvider(ctx, fallbackSession, fp)
					if fallbackErr == nil {
						fmt.Fprintf(os.Stderr, "[browser] fallback: %s took over after %s failed (%v)\n", providerName, backend, err)
						session = fallbackSession
						err = nil
						break
					}
					bm.cleanupSessionResources(fallbackSession, true)
					fmt.Fprintf(os.Stderr, "[browser] fallback %s also failed (%v)\n", providerName, fallbackErr)
				}
			}
		}

		if err != nil {
			finishCreating()
			return nil, err
		}

		bm.mu.RLock()
		recordSessions := bm.config.RecordSessions
		recordingDir := bm.config.RecordingDir
		netObs := bm.config.NetworkObservation
		bm.mu.RUnlock()

		if recordSessions && recordingDir != "" {
			session.recorder = NewCDPRecorder(recordingDir)
		}
		if netErr := session.startNetworkCapture(netObs); netErr != nil && netObs != nil && netObs.OnError != nil {
			netObs.OnError(netErr)
		}

		bm.mu.Lock()
		closed := bm.closed
		if !closed {
			bm.sessions[effectiveID] = session
			bm.activeSession = effectiveID
		}
		bm.mu.Unlock()

		finishCreating()

		if closed {
			bm.cleanupSessionResources(session, true)
			return nil, fmt.Errorf("browser manager is closed")
		}
		return session, nil
	}
}

func (bm *BrowserManager) createCDPSession(_ context.Context, session *BrowserSession) error {
	bm.mu.RLock()
	cdpURL := bm.config.CDPURL
	dialogPolicy := bm.config.DialogPolicy
	dialogTimeout := bm.config.DialogTimeout
	bm.mu.RUnlock()

	session.backendType = BackendCDP
	session.cdpURL = cdpURL
	if session.cdpURL == "" {
		return fmt.Errorf("CDP URL is required")
	}

	allocCtx, allocCancel := chromedp.NewRemoteAllocator(context.Background(), session.cdpURL)
	browserCtx, cancel := chromedp.NewContext(allocCtx)
	session.ctx = browserCtx
	session.cancel = func() {
		cancel()
		allocCancel()
	}

	if dialogPolicy != "" {
		supervisor := NewCDPSupervisor(cdpURL, session.sessionID, dialogPolicy, dialogTimeout)
		if err := supervisor.Start(context.Background()); err != nil {
			session.cancel()
			session.cancel = nil
			session.ctx = nil
			return fmt.Errorf("CDP supervisor failed: %w", err)
		}
		session.supervisor = supervisor
	}

	return nil
}

func (bm *BrowserManager) createCamofoxSession(_ context.Context, session *BrowserSession, targetURL string) error {
	bm.mu.Lock()
	if bm.camofoxClient == nil {
		bm.camofoxClient = CamofoxFromEnv()
	}
	client := bm.camofoxClient
	bm.mu.Unlock()
	if client == nil {
		return fmt.Errorf("camofox not configured")
	}

	tab, err := client.CreateTab(session.sessionID, targetURL)
	if err != nil {
		return fmt.Errorf("camofox create tab failed: %w", err)
	}

	session.backendType = BackendCamofox
	session.camofoxClient = client
	session.mu.Lock()
	session.url = tab.URL
	session.mu.Unlock()

	return nil
}

func (bm *BrowserManager) createLightpandaSession(_ context.Context, session *BrowserSession, targetURL string) error {
	bm.mu.Lock()
	if bm.lightpandaMgr == nil {
		bm.lightpandaMgr = NewLightpandaManager()
	}
	lpMgr := bm.lightpandaMgr
	headless := bm.config.Headless
	dialogPolicy := bm.config.DialogPolicy
	dialogTimeout := bm.config.DialogTimeout
	cmdTimeout := bm.config.CommandTimeout
	bm.mu.Unlock()

	proc, err := lpMgr.StartProcess(context.Background(), session.sessionID, headless)
	if err != nil {
		return fmt.Errorf("lightpanda start failed: %w", err)
	}

	allocCtx, allocCancel := chromedp.NewRemoteAllocator(context.Background(), proc.CDPURL)
	browserCtx, cancel := chromedp.NewContext(allocCtx)

	session.backendType = BackendLightpanda
	session.lightpandaProc = proc
	session.cdpURL = proc.CDPURL
	session.ctx = browserCtx
	session.cancel = func() {
		cancel()
		allocCancel()
	}

	if dialogPolicy != "" {
		supervisor := NewCDPSupervisor(proc.CDPURL, session.sessionID, dialogPolicy, dialogTimeout)
		if err := supervisor.Start(context.Background()); err == nil {
			session.supervisor = supervisor
		}
	}

	if targetURL != "" {
		timeoutCtx, navCancel := context.WithTimeout(browserCtx, cmdTimeout)
		err := chromedp.Run(timeoutCtx, chromedp.Navigate(targetURL))
		navCancel()
		if err != nil {
			return fmt.Errorf("lightpanda navigation failed: %w", err)
		}
		session.mu.Lock()
		session.url = targetURL
		session.mu.Unlock()
	}

	return nil
}

func (bm *BrowserManager) createCloudSession(_ context.Context, session *BrowserSession) error {
	bm.mu.RLock()
	provider := bm.cloudProvider
	backend := DetectBackend(&bm.config)
	dialogPolicy := bm.config.DialogPolicy
	dialogTimeout := bm.config.DialogTimeout
	bm.mu.RUnlock()
	if provider == nil || !provider.IsConfigured() {
		return fmt.Errorf("cloud provider not configured")
	}

	result, err := provider.CreateSession(session.sessionID)
	if err != nil {
		return fmt.Errorf("cloud session creation failed: %w", err)
	}

	session.backendType = backend
	session.cloudProvider = provider
	session.cloudSessionID = result["session_id"]
	session.cdpURL = result["cdp_url"]
	if session.cdpURL == "" {
		if session.cloudSessionID != "" {
			_ = provider.CloseSession(session.cloudSessionID)
			session.cloudSessionID = ""
		}
		return fmt.Errorf("cloud provider did not return a CDP URL")
	}

	allocCtx, allocCancel := chromedp.NewRemoteAllocator(context.Background(), session.cdpURL)
	browserCtx, cancel := chromedp.NewContext(allocCtx)
	session.ctx = browserCtx
	session.cancel = func() {
		cancel()
		allocCancel()
	}

	if dialogPolicy != "" {
		supervisor := NewCDPSupervisor(session.cdpURL, session.sessionID, dialogPolicy, dialogTimeout)
		if err := supervisor.Start(context.Background()); err == nil {
			session.supervisor = supervisor
		}
	}

	return nil
}

func (bm *BrowserManager) createCloudSessionWithProvider(_ context.Context, session *BrowserSession, provider browser_providers.CloudBrowserProvider) error {
	if provider == nil || !provider.IsConfigured() {
		return fmt.Errorf("cloud provider not configured")
	}

	bm.mu.RLock()
	dialogPolicy := bm.config.DialogPolicy
	dialogTimeout := bm.config.DialogTimeout
	bm.mu.RUnlock()

	result, err := provider.CreateSession(session.sessionID)
	if err != nil {
		return fmt.Errorf("cloud session creation failed: %w", err)
	}

	session.cloudProvider = provider
	session.cloudSessionID = result["session_id"]
	session.cdpURL = result["cdp_url"]

	if session.cdpURL == "" {
		if session.cloudSessionID != "" {
			_ = provider.CloseSession(session.cloudSessionID)
			session.cloudSessionID = ""
		}
		return fmt.Errorf("cloud provider did not return a CDP URL")
	}

	allocCtx, allocCancel := chromedp.NewRemoteAllocator(context.Background(), session.cdpURL)
	browserCtx, cancel := chromedp.NewContext(allocCtx)
	session.ctx = browserCtx
	session.cancel = func() {
		cancel()
		allocCancel()
	}

	if dialogPolicy != "" {
		supervisor := NewCDPSupervisor(session.cdpURL, session.sessionID, dialogPolicy, dialogTimeout)
		if err := supervisor.Start(context.Background()); err == nil {
			session.supervisor = supervisor
		}
	}

	return nil
}

func (bm *BrowserManager) createAgentBrowserSession(ctx context.Context, session *BrowserSession) error {
	bm.mu.Lock()
	if bm.agentBrowserMgr == nil {
		bm.agentBrowserMgr = NewAgentBrowserManager()
	}
	abMgr := bm.agentBrowserMgr
	dialogPolicy := bm.config.DialogPolicy
	dialogTimeout := bm.config.DialogTimeout
	bm.mu.Unlock()

	abSession, err := abMgr.EnsureSession(ctx, session.sessionID)
	if err != nil {
		return fmt.Errorf("agent-browser session failed: %w", err)
	}

	session.backendType = BackendAgentBrowser
	session.cdpURL = abSession.CDPURL

	if abSession.CDPURL != "" {
		allocCtx, allocCancel := chromedp.NewRemoteAllocator(context.Background(), abSession.CDPURL)
		browserCtx, cancel := chromedp.NewContext(allocCtx)
		session.ctx = browserCtx
		session.cancel = func() {
			cancel()
			allocCancel()
		}

		if dialogPolicy != "" {
			supervisor := NewCDPSupervisor(abSession.CDPURL, session.sessionID, dialogPolicy, dialogTimeout)
			if err := supervisor.Start(context.Background()); err == nil {
				session.supervisor = supervisor
			}
		}
	}

	return nil
}

func (bm *BrowserManager) createLocalSession(_ context.Context, session *BrowserSession) error {
	bm.mu.RLock()
	vpWidth := bm.config.ViewportWidth
	vpHeight := bm.config.ViewportHeight
	headless := bm.config.Headless
	userAgent := bm.config.UserAgent
	acceptLang := bm.config.AcceptLanguage
	proxyURL := bm.config.ProxyURL
	bm.mu.RUnlock()

	if vpWidth <= 0 {
		vpWidth = 1200 + rand.Intn(201)
	}
	if vpHeight <= 0 {
		vpHeight = 700 + rand.Intn(151)
	}

	chrome, err := FindChrome()
	if err != nil {
		return fmt.Errorf("chrome not found: %w - set CHROME_PATH env var", err)
	}

	opts := []chromedp.ExecAllocatorOption{
		chromedp.ExecPath(chrome.Path),
		chromedp.NoSandbox,
		chromedp.DisableGPU,
		chromedp.Flag("headless", fmt.Sprintf("%v", headless)),
		chromedp.WindowSize(vpWidth, vpHeight),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("disable-features", "Translate,MediaRouter"),
		chromedp.Flag("no-first-run", true),
		chromedp.Flag("no-default-browser-check", true),
		chromedp.Flag("disable-sync", true),
		chromedp.Flag("disable-background-networking", true),
		chromedp.Flag("disable-component-update", true),
		chromedp.Flag("hide-crash-restore-bubble", true),
		chromedp.Flag("password-store", "basic"),
		chromedp.Flag("remote-debugging-port", "0"),
	}

	if userAgent != "" {
		opts = append(opts, chromedp.Flag("user-agent", userAgent))
	} else if ua := os.Getenv("BROWSER_USER_AGENT"); ua != "" {
		opts = append(opts, chromedp.Flag("user-agent", ua))
	}

	if acceptLang == "" {
		acceptLang = os.Getenv("BROWSER_ACCEPT_LANGUAGE")
	}
	if acceptLang == "" {
		acceptLang = "en-US,en;q=0.9,zh-CN;q=0.8,zh;q=0.7"
	}
	opts = append(opts, chromedp.Flag("accept-lang", acceptLang))

	if proxyURL != "" {
		opts = append(opts, chromedp.Flag("proxy-server", proxyURL))
		opts = append(opts, chromedp.Flag("proxy-bypass-list", "localhost;127.0.0.1;[::1]"))
	}

	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), opts...)
	browserCtx, cancel := chromedp.NewContext(allocCtx)

	if err := chromedp.Run(browserCtx); err != nil {
		cancel()
		allocCancel()
		return fmt.Errorf("failed to start local browser (path=%s): %w", chrome.Path, err)
	}

	session.ctx = browserCtx
	session.cancel = func() {
		cancel()
		allocCancel()
	}
	session.backendType = BackendLocal

	return nil
}

func (bm *BrowserManager) cleanupSessionResources(session *BrowserSession, emergency bool) {
	if session == nil {
		return
	}
	if session.supervisor != nil {
		session.supervisor.Stop()
	}
	if session.recorder != nil && session.recorder.IsRecording() {
		_, _ = session.recorder.StopRecording()
	}
	if session.cloudProvider != nil && session.cloudSessionID != "" {
		if emergency {
			session.cloudProvider.EmergencyCleanup(session.cloudSessionID)
		} else {
			_ = session.cloudProvider.CloseSession(session.cloudSessionID)
		}
	}
	if session.camofoxClient != nil {
		_ = session.camofoxClient.CloseTab(session.sessionID)
	}
	bm.mu.RLock()
	lpMgr := bm.lightpandaMgr
	abMgr := bm.agentBrowserMgr
	bm.mu.RUnlock()
	if session.lightpandaProc != nil && lpMgr != nil {
		lpMgr.StopProcess(session.sessionID)
	}
	if session.backendType == BackendAgentBrowser && abMgr != nil {
		abMgr.StopSession(session.sessionID)
	}
	if session.cancel != nil {
		session.cancel()
	}
}

func (bm *BrowserManager) CloseSession(sessionID string) {
	bm.mu.Lock()
	session, ok := bm.sessions[sessionID]
	if ok {
		delete(bm.sessions, sessionID)
		if bm.activeSession == sessionID {
			bm.activeSession = ""
		}
	}
	bm.mu.Unlock()

	if ok {
		bm.cleanupSessionResources(session, false)
	}
}

func (bm *BrowserManager) CleanupInactiveSessions(timeout time.Duration) {
	now := time.Now()
	var expired []*BrowserSession

	bm.mu.Lock()
	for id, session := range bm.sessions {
		session.mu.RLock()
		last := session.lastActivity
		session.mu.RUnlock()
		if now.Sub(last) > timeout {
			expired = append(expired, session)
			delete(bm.sessions, id)
			if bm.activeSession == id {
				bm.activeSession = ""
			}
		}
	}
	bm.mu.Unlock()

	for _, session := range expired {
		bm.cleanupSessionResources(session, true)
	}
}

func (bm *BrowserManager) CloseAll() {
	bm.mu.Lock()
	sessions := make([]*BrowserSession, 0, len(bm.sessions))
	for _, session := range bm.sessions {
		sessions = append(sessions, session)
	}
	abMgr := bm.agentBrowserMgr
	bm.sessions = make(map[string]*BrowserSession)
	bm.activeSession = ""
	bm.mu.Unlock()

	for _, session := range sessions {
		bm.cleanupSessionResources(session, true)
	}
	if abMgr != nil {
		abMgr.StopAll()
	}
}
