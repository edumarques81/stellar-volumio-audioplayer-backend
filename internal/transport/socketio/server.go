// Package socketio provides the Socket.io server for client communication.
package socketio

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/zishang520/socket.io/servers/socket/v3"
	"github.com/zishang520/socket.io/v3/pkg/types"

	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/audio"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/domain/artwork"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/domain/audirvana"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/domain/device"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/domain/display"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/domain/lastplayed"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/domain/library"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/domain/localmusic"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/domain/player"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/domain/sources"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/domain/streaming/qobuz"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/infra/cache"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/infra/lcd"
	mpdclient "github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/infra/mpd"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/infra/netinfo"
	"github.com/edumarques81/stellar-volumio-audioplayer-backend/internal/version"
)

// Server handles Socket.io connections and events.
type Server struct {
	io                   *socket.Server
	playerService        *player.Service
	mpdClient            *mpdclient.Client
	audioController      *audio.Controller
	sourcesService       *sources.Service
	qobuzService         *qobuz.Service
	localMusicService    *localmusic.Service
	libraryService       *library.Service
	cachedService        *library.CachedService
	libraryHandlers      *LibraryHandlers
	cacheHandlers        *CacheHandlers
	enrichmentHandlers   *EnrichmentHandlers
	bioHandlers          *BioHandlers
	lastPlayedHandlers   *LastPlayedHandlers
	lastPlayedSvc        *lastplayed.Service
	lastSeenAlbumKey     string
	lastPlayedMu         sync.Mutex
	systemActionHandlers *SystemActionHandlers
	ingestHandlers       *IngestHandlers
	cacheDB              *cache.DB
	cacheDAO             *cache.DAO
	audirvanaService     *audirvana.Service
	deviceService        *device.Service     // Volumio device identity
	volumioHandlers      *VolumioHandlers    // Volumio Connect compatibility
	remoteAudio          RemoteAudioClient   // nil on Linux/Pi-resident build; set via UseRemoteAudio (M1.E)
	remoteSources        RemoteSourcesClient // nil on Linux/Pi-resident build; set via UseRemoteSources (M1.E.2)
	connLimiter          *ConnectionLimiter  // Limits concurrent external connections
	mu                   sync.RWMutex
	clients              map[string]*socket.Socket
	lastBroadcastMu      sync.Mutex
	lastBroadcastState   map[string]interface{} // Last state sent via BroadcastState for diffing
	// lastBroadcastSeekMs / lastBroadcastSeekAt anchor the seek value clients
	// were last told about, and when. Together they let isStateSame predict
	// the position a dead-reckoning client currently believes it is at, so a
	// discontinuity (track restart, scrub) can be detected even though every
	// field in stateCompareKeys is unchanged. See seekWithinPrediction.
	lastBroadcastSeekMs  int
	lastBroadcastSeekAt  time.Time
	lastBroadcastHasSeek bool
	// nowFn is the clock used for seek prediction. nil means time.Now; tests
	// override it to advance time without sleeping.
	nowFn func() time.Time
	// tickerRecoveredBroadcasts counts state broadcasts emitted by the
	// 1.5s defense-in-depth ticker (in StartMPDWatcher) where the diff
	// said "state changed" but no MPD subsystem event arrived in the
	// preceding tick window. A non-zero value in production means the
	// gompd subsystem watcher is missing events — the ticker is the
	// fallback that recovered the state. Surfaced via the
	// "pushDiagnostics" Socket.IO event each time it increments.
	tickerRecoveredBroadcasts atomic.Int64
	lcdController             lcd.Controller
	// lcdViewState is which screen the LCD kiosk is showing. Unlike
	// lcdController it touches no hardware — it exists so remotes and the
	// kiosk agree on one answer for "what is on the panel right now".
	lcdViewState *lcd.ViewState
	// displayService owns the three-state display mode (live / standby /
	// off) and the night schedules. When nil -- older tests, and any host
	// that never wired it -- the handlers fall back to driving the
	// controller directly, which is the pre-mode behaviour.
	displayService *display.Service
	netReporter    netinfo.Reporter
	airplay        *airplayBundle
	cast           *castBundle
}

// serverBroadcaster adapts the Socket.IO server to the lcd.Broadcaster (and
// future netinfo.Broadcaster, sources.Broadcaster) interfaces. It emits to
// every connected client via the io-level emit.
type serverBroadcaster struct{ s *Server }

func (b serverBroadcaster) Emit(event string, payload any) {
	b.s.io.Emit(event, payload)
}

// Broadcaster returns the global event-broadcasting adapter for this server.
// Passed to infra packages so they can emit without importing zishang520.
func (s *Server) Broadcaster() serverBroadcaster { return serverBroadcaster{s} }

// SetLCDController wires the platform-selected LCD controller. Called from
// main.go after the Server is constructed.
func (s *Server) SetLCDController(c lcd.Controller) { s.lcdController = c }

// SetDisplayService wires the display mode/schedule service. Called from
// main.go after the Server is constructed, before it accepts connections.
func (s *Server) SetDisplayService(d *display.Service) {
	s.displayService = d
	if d == nil {
		return
	}
	// The service changes mode by itself at 22:00 and 05:00; every client
	// has to hear about that, not just the one that asked for something.
	d.SetNotifier(func(status display.Status) {
		s.Broadcaster().Emit("pushLcdStatus", status)
	})
}

// lcdStatusPayload is what `pushLcdStatus` carries. With the display service
// wired it is {mode, isOn}; without it, the legacy {isOn}.
func (s *Server) lcdStatusPayload() any {
	if s.displayService != nil {
		return s.displayService.Status()
	}
	status, _ := s.lcdController.Status()
	return status
}

// displayMode reports the current mode, falling back to the controller's
// boolean when no service is wired.
func (s *Server) displayMode() display.Mode {
	if s.displayService != nil {
		return s.displayService.Mode()
	}
	if status, err := s.lcdController.Status(); err == nil && !status.IsOn {
		return display.ModeOff
	}
	return display.ModeLive
}

// applyDisplayMode routes a mode change through the display service, or
// straight at the hardware when no service is wired.
func (s *Server) applyDisplayMode(mode display.Mode) error {
	if s.displayService != nil {
		return s.displayService.SetMode(mode)
	}
	return s.lcdController.Set(mode.Lit())
}

// broadcastLcdStatus pushes the current status to every client.
func (s *Server) broadcastLcdStatus() {
	s.Broadcaster().Emit("pushLcdStatus", s.lcdStatusPayload())
}

// SetNetReporter wires the platform-selected Reporter. Called from main.go
// after the Server is constructed.
func (s *Server) SetNetReporter(r netinfo.Reporter) { s.netReporter = r }

// UseRemoteAudio wires a RemoteAudioClient that proxies six host-specific
// read handlers to the Pi appliance. Called from cmd/stellar/main.go when
// STELLAR_MOUNT_REMOTE_URL + _TOKEN are both set. When nil, the existing
// handlers fall through to local implementations.
func (s *Server) UseRemoteAudio(r RemoteAudioClient) {
	s.remoteAudio = r
}

// UseRemoteSources wires a RemoteSourcesClient that returns the
// authoritative NAS share list from the Pi mount-control service. M1.E.2.
// When nil, getListNasShares falls through to the local sourcesService.
func (s *Server) UseRemoteSources(r RemoteSourcesClient) {
	s.remoteSources = r
}

// maxExternalClientsFromEnv parses STELLAR_MAX_EXTERNAL_CLIENTS as a positive
// integer. Returns `fallback` if the env is empty, unparseable, or non-positive.
// Centralized so the env-var name appears in only one place.
func maxExternalClientsFromEnv(fallback int) int {
	raw := os.Getenv("STELLAR_MAX_EXTERNAL_CLIENTS")
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		log.Warn().Str("value", raw).Int("fallback", fallback).
			Msg("STELLAR_MAX_EXTERNAL_CLIENTS is not a positive integer; using fallback")
		return fallback
	}
	return n
}

// NewServer creates a new Socket.io server.
// bitPerfect indicates whether the system is configured for bit-perfect audio output.
func NewServer(playerService *player.Service, mpdClient *mpdclient.Client, sourcesService *sources.Service, localMusicSvc *localmusic.Service, bitPerfect bool) (*Server, error) {
	// Configure Socket.io server options
	opts := socket.DefaultServerOptions()
	opts.SetPingTimeout(60 * time.Second)  // Increased to prevent premature disconnects
	opts.SetPingInterval(30 * time.Second) // Ping every 30s, allow 60s for response
	opts.SetCors(&types.Cors{
		Origin:      "*",
		Credentials: true,
	})
	// Enable Engine.IO v3 protocol compatibility for Volumio Connect apps
	// which use Socket.IO v2.x clients (Engine.IO v3 protocol)
	opts.SetAllowEIO3(true)

	server := socket.NewServer(nil, opts)

	// Initialize Qobuz service
	qobuzConfigPath := os.ExpandEnv("$HOME/.stellar/qobuz.json")
	qobuzSvc, err := qobuz.NewService(qobuzConfigPath)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to initialize Qobuz service, streaming features disabled")
	}

	// Initialize cache database
	cacheDB := cache.NewDB(os.ExpandEnv("$HOME/stellar-backend/data/library.db"))
	if err := cacheDB.Open(); err != nil {
		log.Warn().Err(err).Msg("Failed to open cache database, caching disabled")
		cacheDB = nil
	} else {
		log.Info().Msg("Library cache database initialized")
	}

	// Initialize library service with adapters (only if localMusicSvc is provided)
	var librarySvc *library.Service
	var cachedSvc *library.CachedService
	var libraryHandlers *LibraryHandlers
	if localMusicSvc != nil {
		mpdAdapter := NewLibraryMPDAdapter(mpdClient)
		classifierAdapter := NewLibraryClassifierAdapter(localMusicSvc.GetClassifier())
		librarySvc = library.NewService(mpdAdapter, classifierAdapter)
		cachedSvc = library.NewCachedService(mpdAdapter, classifierAdapter, cacheDB)
		// Use CachedService for library handlers to enable caching and artwork resolution
		libraryHandlers = NewLibraryHandlers(cachedSvc)
	}

	// Create cache DAO for enrichment
	var cacheDAO *cache.DAO
	if cacheDB != nil {
		cacheDAO = cache.NewDAO(cacheDB)
	}

	// Initialize device service for Volumio Connect app compatibility
	deviceConfigPath := os.ExpandEnv("$HOME/.stellar/device.json")
	deviceSvc, err := device.NewService(deviceConfigPath)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to initialize device service, Volumio integration may be limited")
	}

	s := &Server{
		io:                server,
		playerService:     playerService,
		mpdClient:         mpdClient,
		audioController:   audio.NewController(bitPerfect),
		sourcesService:    sourcesService,
		qobuzService:      qobuzSvc,
		localMusicService: localMusicSvc,
		libraryService:    librarySvc,
		cachedService:     cachedSvc,
		libraryHandlers:   libraryHandlers,
		cacheDB:           cacheDB,
		cacheDAO:          cacheDAO,
		audirvanaService:  audirvana.NewService(),
		deviceService:     deviceSvc,
		// External-client cap.
		// Originally 1 to match the appliance use case (one user at a time).
		// Post-M1.C the same backend serves multiple clients simultaneously:
		// the Pi kiosk Chromium, the stellar-ios remote, optional Volumio
		// Connect 2.x phone apps. 1 is too low; we currently default to a
		// generous 100 to keep the limiter as a runaway-defense rather than
		// a user-facing cap. Override via STELLAR_MAX_EXTERNAL_CLIENTS when
		// the deployment topology calls for stricter limits.
		connLimiter:  NewConnectionLimiter(maxExternalClientsFromEnv(100)),
		clients:      make(map[string]*socket.Socket),
		lcdViewState: lcd.NewViewState(),
	}

	// Initialize Volumio handlers (must be after s is created)
	s.volumioHandlers = NewVolumioHandlers(deviceSvc, playerService, s)

	// Initialize cache handlers if cached service is available
	if cachedSvc != nil {
		s.cacheHandlers = NewCacheHandlers(cachedSvc, s)
	}

	// Initialize enrichment handlers if cache is available
	if cacheDB != nil && cacheDAO != nil {
		s.enrichmentHandlers = NewEnrichmentHandlers(EnrichmentConfig{
			CacheDir: os.ExpandEnv("$HOME/stellar-backend/data/cache"),
			DB:       cacheDB.DB(),
			CacheDAO: cacheDAO,
		}, s)
	}

	s.setupHandlers()

	return s, nil
}

// SetBioHandlers registers a bio-handler bundle. Pass nil to disable bio
// events (e.g. when the cache DB is unavailable).
//
// Wiring contract: must be called BEFORE the HTTP server starts accepting
// connections (i.e. before mux is wired and ListenAndServe runs). The
// connection callback in setupHandlers reads s.bioHandlers without locking,
// which is safe only under this happens-before relationship.
// Not safe to call once the server is accepting connections.
func (s *Server) SetBioHandlers(h *BioHandlers) {
	s.bioHandlers = h
}

// SetLastPlayed registers the last-played album service. The same service
// powers the library:lastPlayed:get handler, the connect-time
// pushLastPlayedAlbum broadcast, and the MPD watcher's album-boundary
// recorder. Pass nil to disable the feature (e.g. when the cache DB is
// unavailable).
//
// Wiring contract: must be called BEFORE the HTTP server starts accepting
// connections (same constraint as SetBioHandlers).
func (s *Server) SetLastPlayed(svc *lastplayed.Service) {
	s.lastPlayedSvc = svc
	if svc == nil {
		s.lastPlayedHandlers = nil
		return
	}
	s.lastPlayedHandlers = NewLastPlayedHandlers(svc)
}

// SetSystemActionHandlers registers system shutdown/reboot handlers.
// See SystemActionHandlers for the loopback-only auth contract.
//
// Wiring contract: must be called BEFORE the HTTP server starts accepting
// connections (same constraint as SetBioHandlers). The connection callback
// reads s.systemActionHandlers without locking; the read is safe only when
// all writes happen-before the first accepted connection.
func (s *Server) SetSystemActionHandlers(h *SystemActionHandlers) {
	s.systemActionHandlers = h
}

// SetIngestHandlers registers the drop-box ingest handlers.
// See IngestHandlers for the loopback + allowlist auth contract.
//
// Wiring contract: must be called BEFORE the HTTP server starts accepting
// connections (same constraint as SetSystemActionHandlers). The connection
// callback reads s.ingestHandlers without locking.
func (s *Server) SetIngestHandlers(h *IngestHandlers) {
	s.ingestHandlers = h
}

// CacheDB returns the cache database opened during NewServer (or nil if it
// could not be opened). Used by main.go to build the bio service over the
// same *cache.DB instance — re-opening would race the writer connection.
func (s *Server) CacheDB() *cache.DB {
	return s.cacheDB
}

// LibraryService exposes the cached library service for consumers outside the
// Socket.IO transport — currently the UPnP ContentDirectory, which browses the
// same albums, artists and tracks the sockets serve.
//
// It returns the *cached* service on purpose: it is the one with artwork
// resolution and the cache-preserving guards, and a second library service
// would mean a second reader of the same SQLite file.
func (s *Server) LibraryService() LibraryService {
	if s.cachedService == nil {
		return nil
	}
	return s.cachedService
}

// AirplayIsActive reports whether an AirPlay session is currently active.
// Returns false when UseAirplay was not called (AirPlay key unset) or when
// no session is in progress. Safe to call from any goroutine. This is an
// INFORMATIONAL accessor — callers must not use the result to gate hard
// readiness decisions; AirPlay state should be surfaced as metadata only.
func (s *Server) AirplayIsActive() bool {
	if s.airplay == nil || s.airplay.session == nil {
		return false
	}
	return s.airplay.session.Snapshot().IsActive
}

// setupHandlers registers all Socket.io event handlers.
func (s *Server) setupHandlers() {
	s.io.On("connection", func(clients ...any) {
		client := clients[0].(*socket.Socket)
		clientID := string(client.Id())

		// Extract remote IP for connection limiting
		remoteIP := extractRemoteIP(client)
		log.Info().Str("id", clientID).Str("ip", remoteIP).Msg("Client connected")

		// Check connection limit
		allowed, evictedID := s.connLimiter.TryAdd(clientID, remoteIP)
		if !allowed {
			log.Warn().Str("id", clientID).Msg("Connection rejected by limiter")
			client.Disconnect(true)
			return
		}

		// Evict old client if needed
		if evictedID != "" {
			s.mu.RLock()
			oldClient, exists := s.clients[evictedID]
			s.mu.RUnlock()
			if exists {
				log.Info().Str("evicted", evictedID).Str("newClient", clientID).Msg("Evicting old external client")
				oldClient.Emit("pushToastMessage", map[string]interface{}{
					"type":    "warning",
					"title":   "Session Ended",
					"message": "Another device has connected",
				})
				oldClient.Disconnect(true)
				s.mu.Lock()
				delete(s.clients, evictedID)
				s.mu.Unlock()
			}
		}

		s.mu.Lock()
		s.clients[clientID] = client
		s.mu.Unlock()

		// Send initial state after small delay
		go func() {
			time.Sleep(100 * time.Millisecond)
			s.pushState(client)
			s.pushQueue(client)
			// Also send network, LCD, system info, and audio status
			client.Emit("pushNetworkStatus", s.networkStatus())
			client.Emit("pushSystemInfo", s.systemInfo())
			client.Emit("pushLcdStatus", s.lcdStatusPayload())
			if s.displayService != nil {
				client.Emit("pushLcdSettings", s.displayService.Settings())
			}
			// Which screen the kiosk is on. A reconnecting remote needs this
			// to render its VU-meter control in the right state instead of
			// assuming the panel is on the player view.
			client.Emit("pushLcdView", s.lcdViewState.Status())
			client.Emit("pushAudioStatus", s.audioController.GetStatus())
			// Broadcast actual audio engine state (MPD vs Audirvana)
			s.pushAudioEngineState(client)
			// Hydrate the Player view's idle resume state — frontend uses
			// this when MPD has nothing playing on first connect.
			if s.lastPlayedHandlers != nil {
				s.lastPlayedHandlers.PushTo(client)
			}
			// Hydrate AirPlay state too — if a session is active when the
			// client connects, the LCD/iOS app should immediately swap to
			// AirPlay mode rather than waiting for the next shairport
			// metadata frame (which may be tens of seconds away for steady
			// playback).
			s.pushAirplayStateTo(client)
			// And the same for a Cast session, for the same reason: a client
			// that missed the terminal frame would otherwise keep showing a
			// session that has ended.
			s.pushCastStateTo(client)
			// Same reasoning for a drop-box ingest: a preview takes minutes
			// and its result is a broadcast, so a client that reconnects
			// mid-run would otherwise be stranded with no plan and no Import
			// button. Always sends a status — it is the only event that sets
			// the clients' `available`, so a reconnect between runs that got
			// nothing would leave the surface with no ingest UI at all — and
			// additionally replays a plan that is still confirmable.
			s.ingestHandlers.PushTo(client)
		}()

		// Handle disconnect
		client.On("disconnect", func(args ...any) {
			reason := ""
			if len(args) > 0 {
				if r, ok := args[0].(string); ok {
					reason = r
				}
			}
			log.Info().Str("id", clientID).Str("reason", reason).Msg("Client disconnected")

			s.connLimiter.Remove(clientID)
			s.mu.Lock()
			delete(s.clients, clientID)
			s.mu.Unlock()
		})

		// Register library handlers (MPD-driven browsing)
		if s.libraryHandlers != nil {
			s.libraryHandlers.RegisterHandlers(client)
		}

		// Register cache handlers
		if s.cacheHandlers != nil {
			s.cacheHandlers.RegisterHandlers(client)
		}

		// Register enrichment handlers
		if s.enrichmentHandlers != nil {
			s.enrichmentHandlers.RegisterHandlers(client)
		}

		// Register bio handlers (Wikipedia → LLM → SQLite cache)
		if s.bioHandlers != nil {
			s.bioHandlers.RegisterHandlers(client)
		}

		// Register last-played album handler (idle-state resume on boot)
		if s.lastPlayedHandlers != nil {
			s.lastPlayedHandlers.RegisterHandlers(client)
		}

		// Register system shutdown/reboot handlers (loopback-only auth)
		if s.systemActionHandlers != nil {
			s.systemActionHandlers.RegisterHandlers(client)
		}

		// Register drop-box ingest handlers (loopback + allowlist auth)
		if s.ingestHandlers != nil {
			s.ingestHandlers.RegisterHandlers(client)
		}

		// Register Volumio Connect compatibility handlers
		if s.volumioHandlers != nil {
			s.volumioHandlers.RegisterHandlers(client)
		}

		// Register AirPlay command handler (airplay:command) — no-op when
		// UseAirplay was not called during boot.
		s.registerAirplayClient(client)

		// Register Cast handlers (cast:*) — no-op when UseCast was not
		// called during boot.
		s.registerCastClient(client)

		// Player control events
		client.On("getState", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("getState")
			s.pushState(client)
		})

		client.On("play", func(args ...any) {
			log.Debug().Str("id", clientID).Interface("data", args).Msg("play")

			pos := -1 // Default: resume
			if len(args) > 0 {
				if m, ok := args[0].(map[string]interface{}); ok {
					if v, ok := m["value"].(float64); ok {
						pos = int(v)
					}
				}
			}

			if err := s.playerService.Play(pos); err != nil {
				log.Error().Err(err).Msg("Play failed")
			}
		})

		client.On("pause", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("pause")
			if err := s.playerService.Pause(); err != nil {
				log.Error().Err(err).Msg("Pause failed")
			}
		})

		client.On("stop", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("stop")
			if err := s.playerService.Stop(); err != nil {
				log.Error().Err(err).Msg("Stop failed")
			}
		})

		client.On("next", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("next")
			if err := s.playerService.Next(); err != nil {
				log.Error().Err(err).Msg("Next failed")
			}
		})

		client.On("prev", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("prev")
			if err := s.playerService.Previous(); err != nil {
				log.Error().Err(err).Msg("Previous failed")
			}
		})

		client.On("seek", func(args ...any) {
			if len(args) > 0 {
				if pos, ok := args[0].(float64); ok {
					log.Debug().Str("id", clientID).Float64("pos", pos).Msg("seek")
					if err := s.playerService.Seek(int(pos)); err != nil {
						log.Error().Err(err).Msg("Seek failed")
					}
				}
			}
		})

		client.On("volume", func(args ...any) {
			if len(args) > 0 {
				if vol, ok := args[0].(float64); ok {
					log.Debug().Str("id", clientID).Float64("vol", vol).Msg("volume")
					if err := s.playerService.SetVolume(int(vol)); err != nil {
						log.Error().Err(err).Msg("SetVolume failed")
					}
				}
			}
		})

		client.On("mute", func(args ...any) {
			log.Debug().Str("id", clientID).Interface("data", args).Msg("mute")
			// TODO: Implement mute tracking (MPD doesn't have native mute)
		})

		client.On("setRandom", func(args ...any) {
			log.Debug().Str("id", clientID).Interface("data", args).Msg("setRandom")
			if len(args) > 0 {
				if m, ok := args[0].(map[string]interface{}); ok {
					if v, ok := m["value"].(bool); ok {
						if err := s.playerService.SetRandom(v); err != nil {
							log.Error().Err(err).Msg("SetRandom failed")
						}
					}
				}
			}
		})

		client.On("setRepeat", func(args ...any) {
			log.Debug().Str("id", clientID).Interface("data", args).Msg("setRepeat")
			if len(args) > 0 {
				if m, ok := args[0].(map[string]interface{}); ok {
					repeat, _ := m["value"].(bool)
					single, _ := m["repeatSingle"].(bool)
					if err := s.playerService.SetRepeat(repeat, single); err != nil {
						log.Error().Err(err).Msg("SetRepeat failed")
					}
				}
			}
		})

		// Queue events
		client.On("getQueue", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("getQueue")
			s.pushQueue(client)
		})

		client.On("clearQueue", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("clearQueue")
			if err := s.playerService.ClearQueue(); err != nil {
				log.Error().Err(err).Msg("ClearQueue failed")
			}
		})

		client.On("addToQueue", func(args ...any) {
			log.Debug().Str("id", clientID).Interface("data", args).Msg("addToQueue")
			if len(args) > 0 {
				if m, ok := args[0].(map[string]interface{}); ok {
					if uri, ok := m["uri"].(string); ok {
						if err := s.playerService.AddToQueue(uri); err != nil {
							log.Error().Err(err).Msg("AddToQueue failed")
						}
					}
				}
			}
		})

		// Browse events
		client.On("getBrowseSources", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("getBrowseSources")
			sources := s.getBrowseSources()
			client.Emit("pushBrowseSources", sources)
		})

		client.On("browseLibrary", func(args ...any) {
			log.Debug().Str("id", clientID).Interface("data", args).Msg("browseLibrary")

			uri := ""
			if len(args) > 0 {
				if m, ok := args[0].(map[string]interface{}); ok {
					if u, ok := m["uri"].(string); ok {
						uri = u
					}
				}
			}

			// Handle Qobuz URIs
			if strings.HasPrefix(uri, "qobuz://") {
				if s.qobuzService == nil {
					client.Emit("pushBrowseLibrary", map[string]interface{}{
						"navigation": map[string]interface{}{
							"lists": []interface{}{},
						},
						"error": "Qobuz service not available",
					})
					return
				}

				if !s.qobuzService.IsLoggedIn() {
					client.Emit("pushBrowseLibrary", map[string]interface{}{
						"navigation": map[string]interface{}{
							"lists": []interface{}{},
						},
						"error": "not logged in to Qobuz",
					})
					return
				}

				result, err := s.qobuzService.HandleBrowseURI(uri)
				if err != nil {
					log.Error().Err(err).Str("uri", uri).Msg("Qobuz browse failed")
					client.Emit("pushBrowseLibrary", map[string]interface{}{
						"navigation": map[string]interface{}{
							"lists": []interface{}{},
						},
						"error": err.Error(),
					})
					return
				}

				client.Emit("pushBrowseLibrary", result)
				return
			}

			// Handle local library URIs
			result, err := s.playerService.BrowseLibrary(uri)
			if err != nil {
				log.Error().Err(err).Str("uri", uri).Msg("BrowseLibrary failed")
				client.Emit("pushBrowseLibrary", map[string]interface{}{
					"navigation": map[string]interface{}{
						"lists": []interface{}{},
					},
				})
				return
			}
			client.Emit("pushBrowseLibrary", result)
		})

		client.On("replaceAndPlay", func(args ...any) {
			log.Debug().Str("id", clientID).Interface("data", args).Msg("replaceAndPlay")
			if len(args) > 0 {
				if m, ok := args[0].(map[string]interface{}); ok {
					if uri, ok := m["uri"].(string); ok {
						if err := s.playerService.ReplaceAndPlay(uri); err != nil {
							log.Error().Err(err).Msg("ReplaceAndPlay failed")
							return
						}

						// Record play history for local sources
						if s.localMusicService != nil && s.localMusicService.IsLocalSource(uri) {
							title := getString(m, "title")
							artist := getString(m, "artist")
							album := getString(m, "album")
							albumArt := getString(m, "albumart")
							if albumArt == "" {
								albumArt = getString(m, "albumArt")
							}

							// Determine play origin - default to manual track
							origin := localmusic.PlayOriginManualTrack
							if originStr := getString(m, "origin"); originStr != "" {
								switch originStr {
								case "album_context":
									origin = localmusic.PlayOriginAlbumContext
								case "queue":
									origin = localmusic.PlayOriginQueue
								}
							}

							s.localMusicService.RecordTrackPlay(uri, title, artist, album, albumArt, origin)
						}
					}
				}
			}
		})

		// Network status events
		client.On("getNetworkStatus", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("getNetworkStatus")
			client.Emit("pushNetworkStatus", s.networkStatus())
		})

		// LCD control events
		client.On("getLcdStatus", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("getLcdStatus")
			client.Emit("pushLcdStatus", s.lcdStatusPayload())
		})

		// lcdStandby / lcdWake are the original boolean pair and keep their
		// original meaning -- a real hardware off, and back. The iOS app and
		// older frontends speak only these. The three-state model lives in
		// lcdSetMode below.
		client.On("lcdStandby", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("lcdStandby")
			if err := s.applyDisplayMode(display.ModeOff); err != nil {
				log.Error().Err(err).Msg("lcdStandby failed")
				return
			}
			s.broadcastLcdStatus()
		})

		client.On("lcdWake", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("lcdWake")
			if err := s.applyDisplayMode(display.ModeLive); err != nil {
				log.Error().Err(err).Msg("lcdWake failed")
				return
			}
			s.broadcastLcdStatus()
		})

		// lcdSetMode is the three-state control: live, standby, off.
		// Standby is painted by the kiosk and leaves the panel lit, which is
		// the only "off" that touch can undo; off really stops the signal.
		client.On("lcdSetMode", func(args ...any) {
			mode, err := parseLcdSetMode(args)
			if err != nil {
				log.Warn().Err(err).Str("id", clientID).Msg("lcdSetMode rejected")
				return
			}
			log.Debug().Str("id", clientID).Str("mode", string(mode)).Msg("lcdSetMode")
			if err := s.applyDisplayMode(mode); err != nil {
				log.Error().Err(err).Str("mode", string(mode)).Msg("lcdSetMode failed")
				return
			}
			s.broadcastLcdStatus()
		})

		// lcdActivity is the kiosk reporting a touch. Without it the night
		// schedule would black out a screen somebody is using at 23:00,
		// because playback is the only other activity the backend can see.
		client.On("lcdActivity", func(args ...any) {
			if s.displayService == nil {
				return
			}
			s.displayService.MarkActivity()
		})

		// The night schedules: auto-off and auto-restore.
		client.On("getLcdSettings", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("getLcdSettings")
			if s.displayService == nil {
				return
			}
			client.Emit("pushLcdSettings", s.displayService.Settings())
		})

		client.On("setLcdSettings", func(args ...any) {
			if s.displayService == nil {
				return
			}
			next, err := parseLcdSettings(args, s.displayService.Settings())
			if err != nil {
				log.Warn().Err(err).Str("id", clientID).Msg("setLcdSettings rejected")
				return
			}
			applied, err := s.displayService.UpdateSettings(next)
			if err != nil {
				// The schedule is live in memory either way; the client
				// still needs to see what was applied.
				log.Error().Err(err).Msg("setLcdSettings: persist failed")
			}
			log.Info().Interface("settings", applied).Msg("LCD schedule updated")
			s.Broadcaster().Emit("pushLcdSettings", applied)
		})

		// LCD view events — which screen the kiosk shows, as opposed to
		// whether the panel is powered. Both the kiosk (reporting its own
		// local navigation) and remotes (driving it) speak these.
		client.On("getLcdView", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("getLcdView")
			client.Emit("pushLcdView", s.lcdViewState.Status())
		})

		client.On("lcdSetView", func(args ...any) {
			view, wake, err := parseLcdSetView(args)
			if err != nil {
				log.Warn().Err(err).Str("id", clientID).Msg("lcdSetView rejected")
				return
			}
			log.Debug().Str("id", clientID).Str("view", string(view)).Bool("wake", wake).Msg("lcdSetView")

			// Waking is opt-in and requested by the caller, not inferred:
			// a remote asking for the VU meter wants to see it, whereas the
			// kiosk reporting its own navigation is by definition already lit.
			if wake && s.displayMode() != display.ModeLive {
				if setErr := s.applyDisplayMode(display.ModeLive); setErr != nil {
					log.Error().Err(setErr).Msg("lcdSetView wake failed")
				} else {
					s.broadcastLcdStatus()
				}
			}

			// Skip the broadcast when nothing moved, so the kiosk's own
			// report doesn't echo back and re-enter its listener.
			if _, changed := s.lcdViewState.Set(view); !changed {
				return
			}
			lcd.BroadcastView(s.Broadcaster(), s.lcdViewState)
		})

		// Audio status events
		client.On("getAudioStatus", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("getAudioStatus")
			status := s.audioController.GetStatus()
			client.Emit("pushAudioStatus", status)
		})

		// Version info event
		client.On("getVersion", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("getVersion")
			client.Emit("pushVersion", version.GetInfo())
		})

		// System info event
		client.On("getSystemInfo", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("getSystemInfo")
			client.Emit("pushSystemInfo", s.systemInfo())
		})

		// `shutdown` / `reboot` are registered by SystemActionHandlers
		// (see internal/transport/socketio/system_actions.go). Pre-M1.D
		// this file held a duplicate unauthenticated dispatch path; it
		// has been removed in favour of the auth-gated SystemActionHandlers
		// which the Mac/Windows host wires to RemoteSystemActions so the
		// action targets the Pi appliance instead of the backend host.

		// Rescan database event - triggers MPD to scan for new/changed music files
		client.On("rescanDb", func(args ...any) {
			log.Info().Str("id", clientID).Msg("rescanDb requested")
			jobID, err := s.mpdClient.Update("")
			if err != nil {
				log.Error().Err(err).Msg("Failed to start database update")
				client.Emit("pushToastMessage", map[string]interface{}{
					"type":    "error",
					"title":   "Rescan Failed",
					"message": err.Error(),
				})
				return
			}
			log.Info().Int("jobID", jobID).Msg("MPD database update started")
			client.Emit("pushToastMessage", map[string]interface{}{
				"type":    "success",
				"title":   "Rescan Started",
				"message": "Music library rescan has started. This may take a while.",
			})
		})

		// Bit-perfect configuration check event
		client.On("getBitPerfect", func(args ...any) {
			log.Info().Str("id", clientID).Msg("getBitPerfect requested")
			result := s.bitPerfect()
			log.Info().Str("status", result.Status).Int("issues", len(result.Issues)).Int("config", len(result.Config)).Msg("pushBitPerfect")
			client.Emit("pushBitPerfect", result)
		})

		// Playback options event (audio devices)
		client.On("getPlaybackOptions", func(args ...any) {
			log.Info().Str("id", clientID).Msg("getPlaybackOptions requested")
			options := GetPlaybackOptions()
			log.Info().Int("sections", len(options.Options)).Int("cards", len(options.SystemCards)).Msg("pushPlaybackOptions")
			client.Emit("pushPlaybackOptions", options)
		})

		// Set playback settings (change audio output)
		client.On("setPlaybackSettings", func(args ...any) {
			log.Info().Str("id", clientID).Interface("args", args).Msg("setPlaybackSettings requested")

			response := map[string]interface{}{"success": false}

			if len(args) > 0 {
				if m, ok := args[0].(map[string]interface{}); ok {
					if device, ok := m["output_device"].(string); ok {
						if err := SetPlaybackSettings(device); err != nil {
							log.Error().Err(err).Str("device", device).Msg("Failed to set audio output")
							response["error"] = err.Error()
						} else {
							response["success"] = true
							// Broadcast updated playback options to all clients
							options := GetPlaybackOptions()
							s.io.Emit("pushPlaybackOptions", options)
						}
					}
				}
			}

			// Handle callback if provided
			if len(args) > 1 {
				if callback, ok := args[len(args)-1].(func([]any, error)); ok {
					callback([]any{response}, nil)
				}
			}
			client.Emit("pushPlaybackSettings", response)
		})

		// DSD mode events
		client.On("getDsdMode", func(args ...any) {
			log.Info().Str("id", clientID).Msg("getDsdMode requested")
			mode := s.dsdMode()
			log.Info().Str("mode", mode.Mode).Msg("pushDsdMode")
			client.Emit("pushDsdMode", mode)
		})

		client.On("setDsdMode", func(args ...any) {
			log.Info().Str("id", clientID).Interface("args", args).Msg("setDsdMode requested")

			// A malformed payload used to `return` silently here. From the
			// client's side that is indistinguishable from a hung backend:
			// the journal shows the request and then nothing, while
			// getDsdMode keeps working, so "reads fine, writes hang" was the
			// only symptom and it cost a wrong diagnosis. Say what arrived,
			// and unicast a failure ack carrying the current truth so the
			// caller can revert its toggle instead of waiting forever.
			reject := func(reason string, got any) {
				log.Warn().
					Str("id", clientID).
					Str("reason", reason).
					Str("receivedType", fmt.Sprintf("%T", got)).
					Interface("received", got).
					Msg("setDsdMode rejected: malformed payload")
				truth := s.dsdMode()
				truth.Success = false
				truth.Error = reason
				client.Emit("pushDsdMode", truth)
			}

			if len(args) == 0 {
				reject(`setDsdMode expects one argument, an object of the shape {"mode":"native"|"dop"}`, nil)
				return
			}
			m, ok := args[0].(map[string]interface{})
			if !ok {
				reject(`setDsdMode expects an object of the shape {"mode":"native"|"dop"}; a bare string is not accepted`, args[0])
				return
			}
			mode, ok := m["mode"].(string)
			if !ok {
				reject(`setDsdMode payload is missing a string "mode" field`, m["mode"])
				return
			}

			// Remote mode (M1.E.1): proxy write to Pi, broadcast Pi-truth via read helper.
			if s.remoteAudio != nil {
				ack, err := s.remoteAudio.SetDsdMode(mode)
				if err != nil {
					log.Warn().Err(err).Str("path", "/api/audio/dsd").Msg("remote SetDsdMode failed")
					client.Emit("pushDsdMode", DsdModeResponse{Mode: mode, Success: false, Error: err.Error()})
					return
				}
				log.Info().Bool("success", ack.Success).Str("mode", ack.Mode).Msg("remote setDsdMode ack")
				// Broadcast Pi-truth state (fresh read via M1.E helper), not the write-ack.
				freshState := s.dsdMode()
				s.io.Emit("pushDsdMode", freshState)
				return
			}

			// Local mode (Linux Pi-resident build).
			result := SetDsdMode(mode)
			log.Info().Bool("success", result.Success).Str("mode", result.Mode).Msg("pushDsdMode")
			client.Emit("pushDsdMode", result)
			// Broadcast to all clients
			s.io.Emit("pushDsdMode", result)
		})

		// Mixer mode events
		client.On("getMixerMode", func(args ...any) {
			log.Info().Str("id", clientID).Msg("getMixerMode requested")
			mode := s.mixerMode()
			log.Info().Bool("enabled", mode.Enabled).Msg("pushMixerMode")
			client.Emit("pushMixerMode", mode)
		})

		client.On("setMixerMode", func(args ...any) {
			log.Info().Str("id", clientID).Interface("args", args).Msg("setMixerMode requested")

			// Same silent-return trap as setDsdMode above: name what arrived
			// and ack the failure with the current truth so the caller can
			// revert rather than hang.
			reject := func(reason string, got any) {
				log.Warn().
					Str("id", clientID).
					Str("reason", reason).
					Str("receivedType", fmt.Sprintf("%T", got)).
					Interface("received", got).
					Msg("setMixerMode rejected: malformed payload")
				truth := s.mixerMode()
				truth.Success = false
				truth.Error = reason
				client.Emit("pushMixerMode", truth)
			}

			if len(args) == 0 {
				reject(`setMixerMode expects one argument, an object of the shape {"enabled":true|false}`, nil)
				return
			}
			m, ok := args[0].(map[string]interface{})
			if !ok {
				reject(`setMixerMode expects an object of the shape {"enabled":true|false}; a bare boolean is not accepted`, args[0])
				return
			}
			enabled, ok := m["enabled"].(bool)
			if !ok {
				reject(`setMixerMode payload is missing a boolean "enabled" field`, m["enabled"])
				return
			}

			// M1.E.1: route through Pi when wired; broadcast Pi-truth on success.
			if s.remoteAudio != nil {
				result, err := s.remoteAudio.SetMixerMode(enabled)
				if err != nil {
					log.Warn().Err(err).Bool("enabled", enabled).Msg("remote SetMixerMode failed; unicast error to caller")
					client.Emit("pushMixerMode", MixerModeResponse{Enabled: enabled, Success: false, Error: err.Error()})
					return
				}
				log.Info().Bool("success", result.Success).Bool("enabled", result.Enabled).Msg("setMixerMode remote ack")
				truth := s.mixerMode()
				s.io.Emit("pushMixerMode", truth)
				return
			}

			// Local path (Linux Pi-resident build).
			result := SetMixerMode(enabled)
			log.Info().Bool("success", result.Success).Bool("enabled", result.Enabled).Msg("pushMixerMode")
			client.Emit("pushMixerMode", result)
			s.io.Emit("pushMixerMode", result)
		})

		// Apply all bit-perfect settings
		client.On("applyBitPerfect", func(args ...any) {
			log.Info().Str("id", clientID).Msg("applyBitPerfect requested")

			// M1.E.1: route through Pi when wired; broadcast Pi-truth on success.
			if s.remoteAudio != nil {
				ack, err := s.remoteAudio.ApplyBitPerfect()
				if err != nil {
					log.Warn().Err(err).Str("path", "/api/audio/bitperfect/apply").Msg("remote ApplyBitPerfect failed")
					// Unicast the write-ack error to the requesting client only (D5).
					client.Emit("pushApplyBitPerfect", ApplyBitPerfectResponse{
						Success: false,
						Applied: []string{},
						Errors:  []string{err.Error()},
					})
					return
				}
				log.Info().Bool("success", ack.Success).Strs("applied", ack.Applied).Msg("remote applyBitPerfect ack")
				// Unicast the write-ack to the requesting client.
				client.Emit("pushApplyBitPerfect", ack)
				// Broadcast Pi-truth states via M1.E read helpers (D4).
				s.io.Emit("pushBitPerfect", s.bitPerfect())
				s.io.Emit("pushMixerMode", s.mixerMode())
				return
			}

			// Local mode (Linux Pi-resident build) — unchanged from pre-M1.E.1.
			result := ApplyBitPerfect()
			log.Info().Bool("success", result.Success).Strs("applied", result.Applied).Msg("pushApplyBitPerfect")
			client.Emit("pushApplyBitPerfect", result)
			// Refresh bit-perfect status for all clients
			s.io.Emit("pushBitPerfect", GetBitPerfectStatus())
			// Refresh mixer mode for all clients
			s.io.Emit("pushMixerMode", GetMixerMode())
		})

		// ============================================================
		// Music Sources (NAS) Events
		// ============================================================

		// List all configured NAS shares.
		// M1.E.2: when wired (off-appliance backend with mount-control
		// reachable), route through the Pi which is the source of truth for
		// credentials + mount state. The local sourcesService is the
		// fallback for the Pi-resident build and for the Mac when the Pi
		// is unreachable mid-request.
		client.On("getListNasShares", func(args ...any) {
			log.Info().Str("id", clientID).Msg("getListNasShares requested")

			if s.remoteSources != nil {
				if shares, err := s.remoteSources.ListShares(); err == nil {
					log.Info().Int("count", len(shares)).Msg("pushListNasShares (remote)")
					client.Emit("pushListNasShares", shares)
					return
				} else {
					log.Warn().Err(err).Msg("remote sources unreachable; falling back to local")
				}
			}

			if s.sourcesService == nil {
				client.Emit("pushListNasShares", []sources.NasShare{})
				return
			}
			shares, err := s.sourcesService.ListNasShares()
			if err != nil {
				log.Error().Err(err).Msg("Failed to list NAS shares")
				client.Emit("pushListNasShares", []sources.NasShare{})
				return
			}
			log.Info().Int("count", len(shares)).Msg("pushListNasShares (local)")
			client.Emit("pushListNasShares", shares)
		})

		// Add a new NAS share
		client.On("addNasShare", func(args ...any) {
			// Log only the first arg (data map); Socket.IO appends the ack
			// callback as the last arg, which zerolog can't marshal and
			// would emit as "marshaling error: ...".
			var data any
			if len(args) > 0 {
				data = args[0]
			}
			log.Info().Str("id", clientID).Interface("data", data).Msg("addNasShare requested")
			if s.sourcesService == nil {
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   "sources service not available",
				})
				return
			}

			if len(args) == 0 {
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   "missing share data",
				})
				return
			}

			// Parse the request
			dataMap, ok := args[0].(map[string]interface{})
			if !ok {
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   "invalid share data format",
				})
				return
			}

			req := sources.AddNasShareRequest{
				Name:     getString(dataMap, "name"),
				IP:       getString(dataMap, "ip"),
				Path:     getString(dataMap, "path"),
				FSType:   getString(dataMap, "fstype"),
				Username: getString(dataMap, "username"),
				Password: getString(dataMap, "password"),
				Options:  getString(dataMap, "options"),
			}

			// Bound the mount syscall at 6s. The live failure mode is
			// `mount -t nfs` against a non-NFS host hanging the handler
			// goroutine indefinitely; this guarantees the user-visible
			// pushNasShareResult always fires.
			mountCtx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			result, err := s.sourcesService.AddNasShare(mountCtx, req)
			cancel()
			if err != nil {
				log.Error().Err(err).Msg("Failed to add NAS share")
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   err.Error(),
				})
				return
			}

			log.Info().Bool("success", result.Success).Msg("pushNasShareResult")
			client.Emit("pushNasShareResult", result)

			// Also push updated list to all clients
			if result.Success {
				shares, _ := s.sourcesService.ListNasShares()
				s.io.Emit("pushListNasShares", shares)
				// Trigger MPD database update
				if _, err := s.mpdClient.Update(""); err != nil {
					log.Warn().Err(err).Msg("Failed to trigger MPD update after adding NAS share")
				}
			}
		})

		// Delete a NAS share
		client.On("deleteNasShare", func(args ...any) {
			var data any
			if len(args) > 0 {
				data = args[0]
			}
			log.Info().Str("id", clientID).Interface("data", data).Msg("deleteNasShare requested")
			if s.sourcesService == nil {
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   "sources service not available",
				})
				return
			}

			if len(args) == 0 {
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   "missing share ID",
				})
				return
			}

			var shareID string
			if dataMap, ok := args[0].(map[string]interface{}); ok {
				shareID = getString(dataMap, "id")
			} else if id, ok := args[0].(string); ok {
				shareID = id
			}

			if shareID == "" {
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   "invalid share ID",
				})
				return
			}

			deleteCtx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			result, err := s.sourcesService.DeleteNasShare(deleteCtx, shareID)
			cancel()
			if err != nil {
				log.Error().Err(err).Msg("Failed to delete NAS share")
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   err.Error(),
				})
				return
			}

			log.Info().Bool("success", result.Success).Msg("pushNasShareResult")
			client.Emit("pushNasShareResult", result)

			// Also push updated list to all clients
			if result.Success {
				shares, _ := s.sourcesService.ListNasShares()
				s.io.Emit("pushListNasShares", shares)
			}
		})

		// Mount a NAS share
		client.On("mountNasShare", func(args ...any) {
			var data any
			if len(args) > 0 {
				data = args[0]
			}
			log.Info().Str("id", clientID).Interface("data", data).Msg("mountNasShare requested")
			if s.sourcesService == nil {
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   "sources service not available",
				})
				return
			}

			var shareID string
			if len(args) > 0 {
				if dataMap, ok := args[0].(map[string]interface{}); ok {
					shareID = getString(dataMap, "id")
				} else if id, ok := args[0].(string); ok {
					shareID = id
				}
			}

			if shareID == "" {
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   "missing share ID",
				})
				return
			}

			mountCtx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			result, err := s.sourcesService.MountNasShare(mountCtx, shareID)
			cancel()
			if err != nil {
				log.Error().Err(err).Msg("Failed to mount NAS share")
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   err.Error(),
				})
				return
			}

			log.Info().Bool("success", result.Success).Msg("pushNasShareResult")
			client.Emit("pushNasShareResult", result)

			// Push updated list and trigger MPD update
			if result.Success {
				shares, _ := s.sourcesService.ListNasShares()
				s.io.Emit("pushListNasShares", shares)
				if _, err := s.mpdClient.Update(""); err != nil {
					log.Warn().Err(err).Msg("Failed to trigger MPD update after mounting NAS share")
				}
			}
		})

		// Discover NAS devices on the network
		client.On("discoverNasDevices", func(args ...any) {
			log.Info().Str("id", clientID).Msg("discoverNasDevices requested")
			if s.sourcesService == nil {
				client.Emit("pushNasDevices", sources.DiscoverResult{
					Devices: []sources.NasDevice{},
					Error:   "sources service not available",
				})
				return
			}

			// Cap the discovery request at 8s; the discoverer applies a tighter
			// 6s per-tool deadline derived from this so the channel is freed
			// even if both nmblookup and avahi-browse hang.
			discoverCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			result, err := s.sourcesService.DiscoverNasDevices(discoverCtx)
			cancel()
			if err != nil {
				log.Error().Err(err).Msg("Failed to discover NAS devices")
				client.Emit("pushNasDevices", sources.DiscoverResult{
					Devices: []sources.NasDevice{},
					Error:   err.Error(),
				})
				return
			}

			log.Info().Int("count", len(result.Devices)).Msg("pushNasDevices")
			client.Emit("pushNasDevices", result)
		})

		// Browse shares on a NAS device
		client.On("browseNasShares", func(args ...any) {
			var logData any
			if len(args) > 0 {
				logData = args[0]
			}
			log.Info().Str("id", clientID).Interface("data", logData).Msg("browseNasShares requested")
			if s.sourcesService == nil {
				client.Emit("pushBrowseNasShares", sources.BrowseSharesResult{
					Shares: []sources.ShareInfo{},
					Error:  "sources service not available",
				})
				return
			}

			if len(args) == 0 {
				client.Emit("pushBrowseNasShares", sources.BrowseSharesResult{
					Shares: []sources.ShareInfo{},
					Error:  "missing host data",
				})
				return
			}

			data, ok := args[0].(map[string]interface{})
			if !ok {
				client.Emit("pushBrowseNasShares", sources.BrowseSharesResult{
					Shares: []sources.ShareInfo{},
					Error:  "invalid request format",
				})
				return
			}

			host := getString(data, "host")
			if host == "" {
				host = getString(data, "ip")
			}
			username := getString(data, "username")
			password := getString(data, "password")

			if host == "" {
				client.Emit("pushBrowseNasShares", sources.BrowseSharesResult{
					Shares: []sources.ShareInfo{},
					Error:  "host is required",
				})
				return
			}

			browseCtx, browseCancel := context.WithTimeout(context.Background(), 15*time.Second)
			result, err := s.sourcesService.BrowseNasShares(browseCtx, host, username, password)
			browseCancel()
			if err != nil {
				log.Error().Err(err).Str("host", host).Msg("Failed to browse NAS shares")
				client.Emit("pushBrowseNasShares", sources.BrowseSharesResult{
					Shares: []sources.ShareInfo{},
					Error:  err.Error(),
				})
				return
			}

			log.Info().Int("count", len(result.Shares)).Str("host", host).Msg("pushBrowseNasShares")
			client.Emit("pushBrowseNasShares", result)
		})

		// Unmount a NAS share
		client.On("unmountNasShare", func(args ...any) {
			var logData any
			if len(args) > 0 {
				logData = args[0]
			}
			log.Info().Str("id", clientID).Interface("data", logData).Msg("unmountNasShare requested")
			if s.sourcesService == nil {
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   "sources service not available",
				})
				return
			}

			var shareID string
			if len(args) > 0 {
				if data, ok := args[0].(map[string]interface{}); ok {
					shareID = getString(data, "id")
				} else if id, ok := args[0].(string); ok {
					shareID = id
				}
			}

			if shareID == "" {
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   "missing share ID",
				})
				return
			}

			unmountCtx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			result, err := s.sourcesService.UnmountNasShare(unmountCtx, shareID)
			cancel()
			if err != nil {
				log.Error().Err(err).Msg("Failed to unmount NAS share")
				client.Emit("pushNasShareResult", sources.SourceResult{
					Success: false,
					Error:   err.Error(),
				})
				return
			}

			log.Info().Bool("success", result.Success).Msg("pushNasShareResult")
			client.Emit("pushNasShareResult", result)

			// Push updated list AND trigger MPD database update so newly
			// missing media doesn't linger in the browse tree. Mirrors
			// add/mount handlers' MPD-update parity.
			if result.Success {
				shares, _ := s.sourcesService.ListNasShares()
				s.io.Emit("pushListNasShares", shares)
				if _, err := s.mpdClient.Update(""); err != nil {
					log.Warn().Err(err).Msg("Failed to trigger MPD update after unmounting NAS share")
				}
			}
		})

		// ============================================================
		// Streaming Services (Qobuz) Events
		// ============================================================

		// Get Qobuz login status
		client.On("getQobuzStatus", func(args ...any) {
			log.Info().Str("id", clientID).Msg("getQobuzStatus requested")
			if s.qobuzService == nil {
				client.Emit("pushQobuzStatus", map[string]interface{}{
					"loggedIn": false,
					"error":    "Qobuz service not available",
				})
				return
			}
			status := s.qobuzService.GetStatus()
			log.Info().Bool("loggedIn", status.LoggedIn).Str("email", status.Email).Msg("pushQobuzStatus")
			client.Emit("pushQobuzStatus", status)
		})

		// Login to Qobuz
		client.On("qobuzLogin", func(args ...any) {
			log.Info().Str("id", clientID).Msg("qobuzLogin requested")
			if s.qobuzService == nil {
				client.Emit("pushQobuzLoginResult", map[string]interface{}{
					"success": false,
					"error":   "Qobuz service not available",
				})
				return
			}

			if len(args) == 0 {
				client.Emit("pushQobuzLoginResult", map[string]interface{}{
					"success": false,
					"error":   "missing credentials",
				})
				return
			}

			data, ok := args[0].(map[string]interface{})
			if !ok {
				client.Emit("pushQobuzLoginResult", map[string]interface{}{
					"success": false,
					"error":   "invalid request format",
				})
				return
			}

			email := getString(data, "email")
			password := getString(data, "password")

			if email == "" || password == "" {
				client.Emit("pushQobuzLoginResult", map[string]interface{}{
					"success": false,
					"error":   "email and password are required",
				})
				return
			}

			result, err := s.qobuzService.Login(email, password)
			if err != nil {
				log.Error().Err(err).Msg("Qobuz login failed")
				client.Emit("pushQobuzLoginResult", map[string]interface{}{
					"success": false,
					"error":   err.Error(),
				})
				return
			}

			log.Info().Bool("success", result.Success).Msg("pushQobuzLoginResult")
			client.Emit("pushQobuzLoginResult", result)

			// Broadcast updated status to all clients
			if result.Success {
				s.io.Emit("pushQobuzStatus", s.qobuzService.GetStatus())
				// Also update browse sources
				s.broadcastBrowseSources()
			}
		})

		// Logout from Qobuz
		client.On("qobuzLogout", func(args ...any) {
			log.Info().Str("id", clientID).Msg("qobuzLogout requested")
			if s.qobuzService == nil {
				client.Emit("pushQobuzLogoutResult", map[string]interface{}{
					"success": false,
					"error":   "Qobuz service not available",
				})
				return
			}

			if err := s.qobuzService.Logout(); err != nil {
				log.Error().Err(err).Msg("Qobuz logout failed")
				client.Emit("pushQobuzLogoutResult", map[string]interface{}{
					"success": false,
					"error":   err.Error(),
				})
				return
			}

			log.Info().Msg("Qobuz logout successful")
			client.Emit("pushQobuzLogoutResult", map[string]interface{}{
				"success": true,
				"message": "Successfully logged out from Qobuz",
			})

			// Broadcast updated status to all clients
			s.io.Emit("pushQobuzStatus", s.qobuzService.GetStatus())
			// Also update browse sources
			s.broadcastBrowseSources()
		})

		// Search Qobuz
		client.On("qobuzSearch", func(args ...any) {
			log.Info().Str("id", clientID).Interface("args", args).Msg("qobuzSearch requested")
			if s.qobuzService == nil {
				client.Emit("pushQobuzSearchResult", map[string]interface{}{
					"error": "Qobuz service not available",
				})
				return
			}

			if !s.qobuzService.IsLoggedIn() {
				client.Emit("pushQobuzSearchResult", map[string]interface{}{
					"error": "not logged in to Qobuz",
				})
				return
			}

			if len(args) == 0 {
				client.Emit("pushQobuzSearchResult", map[string]interface{}{
					"error": "missing search query",
				})
				return
			}

			data, ok := args[0].(map[string]interface{})
			if !ok {
				client.Emit("pushQobuzSearchResult", map[string]interface{}{
					"error": "invalid request format",
				})
				return
			}

			query := getString(data, "query")
			if query == "" {
				client.Emit("pushQobuzSearchResult", map[string]interface{}{
					"error": "query is required",
				})
				return
			}

			limit := 50
			if l, ok := data["limit"].(float64); ok {
				limit = int(l)
			}

			result, err := s.qobuzService.Search(query, limit)
			if err != nil {
				log.Error().Err(err).Str("query", query).Msg("Qobuz search failed")
				client.Emit("pushQobuzSearchResult", map[string]interface{}{
					"error": err.Error(),
				})
				return
			}

			log.Info().Str("query", query).Msg("pushQobuzSearchResult")
			client.Emit("pushQobuzSearchResult", result)
		})

		// ============================================================
		// Local Music Events (Local + USB only, excludes NAS/Streaming)
		// ============================================================

		// Get local albums (local disk + USB only)
		client.On("getLocalAlbums", func(args ...any) {
			log.Info().Str("id", clientID).Interface("args", args).Msg("getLocalAlbums requested")
			if s.localMusicService == nil {
				client.Emit("pushLocalAlbums", map[string]interface{}{
					"albums":      []interface{}{},
					"totalCount":  0,
					"filteredOut": 0,
					"error":       "local music service not available",
				})
				return
			}

			// Parse request parameters
			req := localmusic.GetLocalAlbumsRequest{
				Sort:  localmusic.AlbumSortAlphabetical,
				Limit: 0, // No limit by default
			}

			if len(args) > 0 {
				if data, ok := args[0].(map[string]interface{}); ok {
					if sort, ok := data["sort"].(string); ok {
						req.Sort = localmusic.AlbumSortOrder(sort)
					}
					if query, ok := data["query"].(string); ok {
						req.Query = query
					}
					if limit, ok := data["limit"].(float64); ok {
						req.Limit = int(limit)
					}
				}
			}

			resp := s.localMusicService.GetLocalAlbums(req)
			log.Info().
				Int("albumCount", len(resp.Albums)).
				Int("filteredOut", resp.FilteredOut).
				Str("sort", string(req.Sort)).
				Msg("pushLocalAlbums")
			client.Emit("pushLocalAlbums", resp)
		})

		// Get last played tracks (local sources + manual plays only)
		client.On("getLastPlayedTracks", func(args ...any) {
			log.Info().Str("id", clientID).Interface("args", args).Msg("getLastPlayedTracks requested")
			if s.localMusicService == nil {
				client.Emit("pushLastPlayedTracks", map[string]interface{}{
					"tracks":     []interface{}{},
					"totalCount": 0,
					"error":      "local music service not available",
				})
				return
			}

			// Parse request parameters
			req := localmusic.GetLastPlayedRequest{
				Sort:  localmusic.TrackSortLastPlayed,
				Limit: 50,
			}

			if len(args) > 0 {
				if data, ok := args[0].(map[string]interface{}); ok {
					if sort, ok := data["sort"].(string); ok {
						req.Sort = localmusic.TrackSortOrder(sort)
					}
					if limit, ok := data["limit"].(float64); ok {
						req.Limit = int(limit)
					}
				}
			}

			resp := s.localMusicService.GetLastPlayedTracks(req)
			log.Info().
				Int("trackCount", len(resp.Tracks)).
				Str("sort", string(req.Sort)).
				Msg("pushLastPlayedTracks")
			client.Emit("pushLastPlayedTracks", resp)
		})

		// Get tracks for a specific album
		client.On("getAlbumTracks", func(args ...any) {
			log.Info().Str("id", clientID).Interface("args", args).Msg("getAlbumTracks requested")
			if s.localMusicService == nil {
				client.Emit("pushAlbumTracks", map[string]interface{}{
					"tracks":     []interface{}{},
					"totalCount": 0,
					"error":      "local music service not available",
				})
				return
			}

			// Parse request parameters
			req := localmusic.GetAlbumTracksRequest{}

			if len(args) > 0 {
				if data, ok := args[0].(map[string]interface{}); ok {
					if albumUri, ok := data["albumUri"].(string); ok {
						req.AlbumURI = albumUri
					}
				}
			}

			resp := s.localMusicService.GetAlbumTracks(req)
			log.Info().
				Str("albumUri", req.AlbumURI).
				Int("trackCount", len(resp.Tracks)).
				Msg("pushAlbumTracks")
			client.Emit("pushAlbumTracks", resp)
		})

		// Record a manual track play (for history tracking)
		client.On("recordTrackPlay", func(args ...any) {
			log.Debug().Str("id", clientID).Interface("args", args).Msg("recordTrackPlay requested")

			// Fire-and-forget: there is no ack event in the contract for this
			// one, so a dropped call can only ever surface as a gap in the
			// play history. Warn-log the reason so that gap is explainable.
			drop := func(reason string, got any) {
				log.Warn().
					Str("id", clientID).
					Str("reason", reason).
					Str("receivedType", fmt.Sprintf("%T", got)).
					Interface("received", got).
					Msg("recordTrackPlay dropped: play not recorded")
			}

			if s.localMusicService == nil {
				drop("local music service not available", nil)
				return
			}

			if len(args) == 0 {
				drop(`recordTrackPlay expects one argument, an object carrying at least {"uri":"..."}`, nil)
				return
			}

			data, ok := args[0].(map[string]interface{})
			if !ok {
				drop(`recordTrackPlay expects an object payload carrying at least {"uri":"..."}`, args[0])
				return
			}

			uri := getString(data, "uri")
			if uri == "" {
				drop(`recordTrackPlay payload has an empty or missing "uri"`, data["uri"])
				return
			}

			title := getString(data, "title")
			artist := getString(data, "artist")
			album := getString(data, "album")
			albumArt := getString(data, "albumArt")
			originStr := getString(data, "origin")

			origin := localmusic.PlayOriginManualTrack
			switch originStr {
			case "album_context":
				origin = localmusic.PlayOriginAlbumContext
			case "autoplay_next":
				origin = localmusic.PlayOriginAutoplayNext
			case "queue":
				origin = localmusic.PlayOriginQueue
			}

			s.localMusicService.RecordTrackPlay(uri, title, artist, album, albumArt, origin)
			log.Debug().
				Str("uri", uri).
				Str("origin", string(origin)).
				Msg("Track play recorded")
		})

		// Get history statistics
		client.On("getHistoryStats", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("getHistoryStats requested")
			if s.localMusicService == nil {
				client.Emit("pushHistoryStats", map[string]interface{}{
					"error": "local music service not available",
				})
				return
			}

			stats := s.localMusicService.GetHistoryStats()
			client.Emit("pushHistoryStats", stats)
		})

		// Clear history
		client.On("clearHistory", func(args ...any) {
			log.Info().Str("id", clientID).Msg("clearHistory requested")
			if s.localMusicService == nil {
				return
			}

			s.localMusicService.ClearHistory()
			client.Emit("pushHistoryCleared", map[string]interface{}{
				"success": true,
			})
		})

		// ============================================================
		// Audirvana Integration Events
		// ============================================================

		// Get Audirvana status (detection and discovery)
		client.On("getAudirvanaStatus", func(args ...any) {
			log.Info().Str("id", clientID).Msg("getAudirvanaStatus requested")
			if s.audirvanaService == nil {
				client.Emit("pushAudirvanaStatus", audirvana.Status{
					Installed: false,
					Service: audirvana.ServiceStatus{
						Loaded:  false,
						Enabled: false,
						Active:  false,
						Running: false,
					},
					Instances: []audirvana.Instance{},
					Error:     "audirvana service not available",
				})
				return
			}

			status := s.audirvanaService.GetStatus()
			log.Info().
				Bool("installed", status.Installed).
				Bool("running", status.Service.Running).
				Int("instances", len(status.Instances)).
				Msg("pushAudirvanaStatus")
			client.Emit("pushAudirvanaStatus", status)
		})

		// Start Audirvana service
		client.On("audirvanaStartService", func(args ...any) {
			log.Info().Str("id", clientID).Msg("audirvanaStartService requested")
			if s.audirvanaService == nil {
				client.Emit("pushAudirvanaStatus", audirvana.Status{
					Error: "audirvana service not available",
				})
				return
			}

			if err := s.audirvanaService.StartService(); err != nil {
				log.Error().Err(err).Msg("Failed to start Audirvana service")
				client.Emit("pushAudirvanaStatus", audirvana.Status{
					Error: "Failed to start service: " + err.Error(),
				})
				return
			}

			// Wait a moment for service to start, then get status
			time.Sleep(2 * time.Second)
			status := s.audirvanaService.GetStatus()
			client.Emit("pushAudirvanaStatus", status)
			// Broadcast to all clients
			s.io.Emit("pushAudirvanaStatus", status)
		})

		// Stop Audirvana service
		client.On("audirvanaStopService", func(args ...any) {
			log.Info().Str("id", clientID).Msg("audirvanaStopService requested")
			if s.audirvanaService == nil {
				client.Emit("pushAudirvanaStatus", audirvana.Status{
					Error: "audirvana service not available",
				})
				return
			}

			if err := s.audirvanaService.StopService(); err != nil {
				log.Error().Err(err).Msg("Failed to stop Audirvana service")
				client.Emit("pushAudirvanaStatus", audirvana.Status{
					Error: "Failed to stop service: " + err.Error(),
				})
				return
			}

			// Wait a moment for service to stop, then get status
			time.Sleep(1 * time.Second)
			status := s.audirvanaService.GetStatus()
			client.Emit("pushAudirvanaStatus", status)
			// Broadcast to all clients
			s.io.Emit("pushAudirvanaStatus", status)
		})

		// ==================== PLAYLIST HANDLERS ====================

		// List all playlists
		client.On("listPlaylist", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("listPlaylist requested")
			playlists, err := s.mpdClient.ListPlaylists()
			if err != nil {
				log.Error().Err(err).Msg("Failed to list playlists")
				client.Emit("pushListPlaylist", []string{})
				return
			}
			client.Emit("pushListPlaylist", playlists)
		})

		// Create a new playlist (saves current queue)
		client.On("createPlaylist", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("createPlaylist requested")
			if len(args) == 0 {
				log.Warn().Msg("createPlaylist: no arguments")
				return
			}

			var name string
			switch v := args[0].(type) {
			case map[string]interface{}:
				name = getString(v, "name")
			case string:
				name = v
			}

			if name == "" {
				log.Warn().Msg("createPlaylist: empty name")
				client.Emit("pushToastMessage", map[string]interface{}{
					"type":    "error",
					"title":   "Error",
					"message": "Playlist name cannot be empty",
				})
				return
			}

			// Save current queue as playlist
			if err := s.mpdClient.SavePlaylist(name); err != nil {
				log.Error().Err(err).Str("name", name).Msg("Failed to create playlist")
				client.Emit("pushToastMessage", map[string]interface{}{
					"type":    "error",
					"title":   "Error",
					"message": "Failed to create playlist: " + err.Error(),
				})
				return
			}

			log.Info().Str("name", name).Msg("Playlist created")
			client.Emit("pushToastMessage", map[string]interface{}{
				"type":    "success",
				"title":   "Playlist Created",
				"message": "Playlist '" + name + "' created",
			})

			// Refresh playlist list
			playlists, _ := s.mpdClient.ListPlaylists()
			client.Emit("pushListPlaylist", playlists)
		})

		// Delete a playlist
		client.On("deletePlaylist", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("deletePlaylist requested")
			if len(args) == 0 {
				log.Warn().Msg("deletePlaylist: no arguments")
				return
			}

			var name string
			switch v := args[0].(type) {
			case map[string]interface{}:
				name = getString(v, "name")
			case string:
				name = v
			}

			if name == "" {
				log.Warn().Msg("deletePlaylist: empty name")
				return
			}

			if err := s.mpdClient.DeletePlaylist(name); err != nil {
				log.Error().Err(err).Str("name", name).Msg("Failed to delete playlist")
				client.Emit("pushToastMessage", map[string]interface{}{
					"type":    "error",
					"title":   "Error",
					"message": "Failed to delete playlist: " + err.Error(),
				})
				return
			}

			log.Info().Str("name", name).Msg("Playlist deleted")
			client.Emit("pushToastMessage", map[string]interface{}{
				"type":    "success",
				"title":   "Playlist Deleted",
				"message": "Playlist '" + name + "' deleted",
			})

			// Refresh playlist list
			playlists, _ := s.mpdClient.ListPlaylists()
			client.Emit("pushListPlaylist", playlists)
		})

		// Play a playlist (load and start playing)
		client.On("playPlaylist", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("playPlaylist requested")
			if len(args) == 0 {
				log.Warn().Msg("playPlaylist: no arguments")
				return
			}

			var name string
			switch v := args[0].(type) {
			case map[string]interface{}:
				name = getString(v, "name")
			case string:
				name = v
			}

			if name == "" {
				log.Warn().Msg("playPlaylist: empty name")
				return
			}

			if err := s.mpdClient.LoadPlaylist(name, true); err != nil {
				log.Error().Err(err).Str("name", name).Msg("Failed to play playlist")
				client.Emit("pushToastMessage", map[string]interface{}{
					"type":    "error",
					"title":   "Error",
					"message": "Failed to play playlist: " + err.Error(),
				})
				return
			}

			log.Info().Str("name", name).Msg("Playing playlist")

			// Unicast to requesting client only; MPD watcher handles broadcast
			s.pushState(client)
			s.pushQueue(client)
		})

		// Add item to a playlist
		client.On("addToPlaylist", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("addToPlaylist requested")
			if len(args) == 0 {
				log.Warn().Msg("addToPlaylist: no arguments")
				return
			}

			data, ok := args[0].(map[string]interface{})
			if !ok {
				log.Warn().Msg("addToPlaylist: invalid argument type")
				return
			}

			playlistName := getString(data, "name")
			uri := getString(data, "uri")
			title := getString(data, "title")

			if playlistName == "" || uri == "" {
				log.Warn().Msg("addToPlaylist: missing name or uri")
				return
			}

			if err := s.mpdClient.PlaylistAdd(playlistName, uri); err != nil {
				log.Error().Err(err).Str("playlist", playlistName).Str("uri", uri).Msg("Failed to add to playlist")
				client.Emit("pushToastMessage", map[string]interface{}{
					"type":    "error",
					"title":   "Error",
					"message": "Failed to add to playlist: " + err.Error(),
				})
				return
			}

			displayName := title
			if displayName == "" {
				displayName = uri
			}
			log.Info().Str("playlist", playlistName).Str("uri", uri).Msg("Added to playlist")
			client.Emit("pushToastMessage", map[string]interface{}{
				"type":    "success",
				"title":   "Added to Playlist",
				"message": displayName + " added to '" + playlistName + "'",
			})
		})

		// Remove item from a playlist
		client.On("removeFromPlaylist", func(args ...any) {
			log.Debug().Str("id", clientID).Msg("removeFromPlaylist requested")
			if len(args) == 0 {
				log.Warn().Msg("removeFromPlaylist: no arguments")
				return
			}

			data, ok := args[0].(map[string]interface{})
			if !ok {
				log.Warn().Msg("removeFromPlaylist: invalid argument type")
				return
			}

			playlistName := getString(data, "name")
			uri := getString(data, "uri")

			if playlistName == "" || uri == "" {
				log.Warn().Msg("removeFromPlaylist: missing name or uri")
				return
			}

			// Find the position of the song in the playlist
			pos, err := s.mpdClient.FindSongInPlaylist(playlistName, uri)
			if err != nil {
				log.Error().Err(err).Msg("Failed to find song in playlist")
				client.Emit("pushToastMessage", map[string]interface{}{
					"type":    "error",
					"title":   "Error",
					"message": "Failed to find song in playlist",
				})
				return
			}

			if pos < 0 {
				log.Warn().Str("uri", uri).Msg("Song not found in playlist")
				client.Emit("pushToastMessage", map[string]interface{}{
					"type":    "error",
					"title":   "Not Found",
					"message": "Song not found in playlist",
				})
				return
			}

			if err := s.mpdClient.PlaylistDelete(playlistName, pos); err != nil {
				log.Error().Err(err).Str("playlist", playlistName).Int("pos", pos).Msg("Failed to remove from playlist")
				client.Emit("pushToastMessage", map[string]interface{}{
					"type":    "error",
					"title":   "Error",
					"message": "Failed to remove from playlist: " + err.Error(),
				})
				return
			}

			log.Info().Str("playlist", playlistName).Str("uri", uri).Msg("Removed from playlist")
			client.Emit("pushToastMessage", map[string]interface{}{
				"type":    "success",
				"title":   "Removed",
				"message": "Item removed from '" + playlistName + "'",
			})
		})

		// Reload-all-clients channel. Any client may request a fan-out reload
		// (used by the NavColumn Refresh button after a library:cache rebuild
		// completes) so the LCD kiosk picks up freshly-cached data even when
		// the tap came from a different client.
		client.On("clients:reload", func(args ...any) {
			log.Info().Str("id", clientID).Msg("clients:reload requested; broadcasting pushClientsReload")
			s.io.Emit("pushClientsReload", map[string]interface{}{})
		})
	})
}

// extractRemoteIP gets the client's remote IP from the Socket.IO handshake.
// Handles both IPv4 ("192.168.1.100:54321") and IPv6 ("[::1]:45862") formats.
func extractRemoteIP(client *socket.Socket) string {
	hs := client.Handshake()
	if hs == nil {
		return ""
	}
	addr := hs.Address
	// net.SplitHostPort handles both IPv4:port and [IPv6]:port
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// getString safely extracts a string from a map.
func getString(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// getBrowseSources returns the list of available music sources.
func (s *Server) getBrowseSources() []map[string]interface{} {
	sources := []map[string]interface{}{
		{
			"name":        "Music Library",
			"uri":         "music-library",
			"plugin_type": "music_service",
			"plugin_name": "mpd",
			"albumart":    "/albumart?sourceicon=music_service/mpd/musiclibraryicon.svg",
		},
	}

	// Add Qobuz if logged in
	if s.qobuzService != nil && s.qobuzService.IsLoggedIn() {
		qobuzSource := s.qobuzService.GetBrowseSource()
		if qobuzSource != nil {
			sources = append(sources, map[string]interface{}{
				"name":        qobuzSource.Name,
				"uri":         qobuzSource.URI,
				"plugin_type": qobuzSource.PluginType,
				"plugin_name": qobuzSource.PluginName,
				"albumart":    qobuzSource.AlbumArt,
				"icon":        qobuzSource.Icon,
			})
		}
	}

	return sources
}

// broadcastBrowseSources sends updated browse sources to all clients.
func (s *Server) broadcastBrowseSources() {
	sources := s.getBrowseSources()
	s.io.Emit("pushBrowseSources", sources)
}

// maybeRecordLastPlayed persists an album-boundary record when the player
// state reports a new album in play status. Track changes within the same
// album are deduped via lastSeenAlbumKey. The persisted row is then
// broadcast as pushLastPlayedAlbum to all clients so any disconnected
// frontend reconnecting later picks up the resume state.
func (s *Server) maybeRecordLastPlayed(state map[string]interface{}) {
	if s.lastPlayedSvc == nil {
		return
	}
	status, _ := state["status"].(string)
	if status != "play" {
		return
	}
	artist, _ := state["artist"].(string)
	album, _ := state["album"].(string)
	if strings.TrimSpace(artist) == "" || strings.TrimSpace(album) == "" {
		return
	}
	key := strings.ToLower(strings.TrimSpace(artist)) + "|" + strings.ToLower(strings.TrimSpace(album))

	s.lastPlayedMu.Lock()
	if s.lastSeenAlbumKey == key {
		s.lastPlayedMu.Unlock()
		return
	}
	s.lastSeenAlbumKey = key
	s.lastPlayedMu.Unlock()

	albumArt, _ := state["albumart"].(string)
	uri, _ := state["uri"].(string)
	trackType, _ := state["trackType"].(string)
	sampleRate, _ := state["samplerate"].(string)
	bitDepth, _ := state["bitdepth"].(string)

	if err := s.lastPlayedSvc.Record(lastplayed.Album{
		Artist:     artist,
		Album:      album,
		AlbumArt:   albumArt,
		TrackURI:   uri,
		TrackType:  trackType,
		SampleRate: sampleRate,
		BitDepth:   bitDepth,
	}); err != nil {
		log.Warn().Err(err).Str("artist", artist).Str("album", album).Msg("Record last-played failed")
		return
	}
	log.Debug().Str("artist", artist).Str("album", album).Msg("Recorded last-played album")

	if s.lastPlayedHandlers != nil {
		s.lastPlayedHandlers.BroadcastTo(s.io)
	}
}

// systemInfo returns the SystemInfo to emit. When remoteAudio is wired
// (M1.E remote mode), proxies to the Pi appliance and returns
// SystemInfo{} on any error so Settings renders "—". Otherwise returns
// the host's own SystemInfo (Linux Pi-resident build path).
//
// In remote mode the Pi response carries identity (host/hardware/etc)
// but not the running binary's version+buildtime — those are merged
// from the Mac binary so the Version display in Settings remains
// honest about what's actually running.
func (s *Server) systemInfo() SystemInfo {
	if s.remoteAudio == nil {
		return GetSystemInfo()
	}
	info, err := s.remoteAudio.SystemInfo()
	if err != nil {
		log.Warn().Err(err).Str("path", "/api/system/info").Msg("remote SystemInfo failed; emitting zero value")
		return SystemInfo{}
	}
	info.SystemVersion = version.GetInfo().Version
	info.BuildDate = version.GetInfo().BuildTime
	return info
}

// networkStatus returns the network status to emit. When remoteAudio is
// wired (M1.E remote mode), proxies to the Pi appliance. On error,
// returns netinfo.Status{} (zero value) so Settings renders "—".
// Otherwise reads from the local netReporter.
func (s *Server) networkStatus() netinfo.Status {
	if s.remoteAudio == nil {
		return s.netReporter.GetStatus()
	}
	status, err := s.remoteAudio.NetworkStatus()
	if err != nil {
		log.Warn().Err(err).Str("path", "/api/network/status").Msg("remote NetworkStatus failed; emitting zero value")
		return netinfo.Status{}
	}
	return status
}

// bitPerfect returns BitPerfectStatus to emit. When remoteAudio is wired,
// proxies to the Pi appliance; on error returns BitPerfectStatus{} so
// Settings renders an empty state instead of fabricated Mac-local data.
func (s *Server) bitPerfect() BitPerfectStatus {
	if s.remoteAudio == nil {
		return GetBitPerfectStatus()
	}
	got, err := s.remoteAudio.BitPerfect()
	if err != nil {
		log.Warn().Err(err).Str("path", "/api/audio/bitperfect").Msg("remote BitPerfect failed; emitting zero value")
		return BitPerfectStatus{}
	}
	return got
}

// dsdMode returns DsdModeResponse to emit. On Pi-unreachable returns a
// safe fallback ({Mode:"native", Success:false}) so the frontend's
// 'native' | 'dop' type remains valid.
func (s *Server) dsdMode() DsdModeResponse {
	if s.remoteAudio == nil {
		return GetDsdMode()
	}
	got, err := s.remoteAudio.DsdMode()
	if err != nil {
		log.Warn().Err(err).Str("path", "/api/audio/dsd").Msg("remote DsdMode failed; emitting safe fallback")
		return DsdModeResponse{Mode: "native", Success: false}
	}
	return got
}

// mixerMode returns MixerModeResponse. On Pi-unreachable returns a safe
// fallback ({Enabled:false, Success:false}) so the toggle defaults to off.
func (s *Server) mixerMode() MixerModeResponse {
	if s.remoteAudio == nil {
		return GetMixerMode()
	}
	got, err := s.remoteAudio.MixerMode()
	if err != nil {
		log.Warn().Err(err).Str("path", "/api/audio/mixer").Msg("remote MixerMode failed; emitting safe fallback")
		return MixerModeResponse{Enabled: false, Success: false}
	}
	return got
}

// pushState sends current state to a client.
func (s *Server) pushState(client *socket.Socket) {
	state, err := s.playerService.GetState()
	if err != nil {
		log.Error().Err(err).Msg("Failed to get state")
		return
	}
	client.Emit("pushState", state)
}

// pushQueue sends current queue to a client.
func (s *Server) pushQueue(client *socket.Socket) {
	queue, err := s.playerService.GetQueue()
	if err != nil {
		log.Error().Err(err).Msg("Failed to get queue")
		return
	}
	client.Emit("pushQueue", queue)
}

// BroadcastState sends state to all connected clients, skipping if unchanged.
func (s *Server) BroadcastState() {
	s.broadcastStateOnce()
}

// broadcastStateOnce is the underlying state-broadcast implementation. It
// returns true if a broadcast was actually emitted (i.e. state differed from
// the last broadcast and GetState succeeded). Used by the watcher's ticker to
// distinguish "ticker fired but state unchanged" (steady state, no-op) from
// "ticker fired and recovered a missed update".
func (s *Server) broadcastStateOnce() bool {
	if s.playerService == nil {
		return false
	}
	state, err := s.playerService.GetState()
	if err != nil {
		log.Error().Err(err).Msg("Failed to get state for broadcast")
		return false
	}

	// State diffing: skip broadcast if key fields haven't changed
	if s.isStateSame(state) {
		log.Debug().Msg("State unchanged, skipping broadcast")
		return false
	}
	s.saveLastState(state)

	// Album-boundary detection: persist the album as last-played whenever
	// MPD reports a new album in play state. Only "play" — skipping
	// past stop/pause prevents recording the moment a user clears the
	// queue. Same-album track-to-track transitions are deduped via
	// lastSeenAlbumKey.
	s.maybeRecordLastPlayed(state)

	s.io.Emit("pushState", state)

	// Update audio controller with current state
	mpdState, _ := state["status"].(string)
	audioFormat := ""
	if sr, ok := state["samplerate"].(string); ok {
		audioFormat = sr
		if bd, ok := state["bitdepth"].(string); ok {
			audioFormat += ":" + bd
		}
		if ch, ok := state["channels"].(string); ok {
			audioFormat += ":" + ch
		}
	}

	if s.audioController.UpdateFromMPDStatus(mpdState, audioFormat) {
		s.BroadcastAudioStatus()
	}

	if log.Debug().Enabled() {
		data, _ := json.Marshal(state)
		s.mu.RLock()
		clientCount := len(s.clients)
		s.mu.RUnlock()
		log.Debug().RawJSON("state", data).Int("clients", clientCount).Msg("Broadcast state")
	}
	return true
}

// stateCompareKeys are the fields checked for state diffing.
// stateCompareKeys excludes "seek" because the frontend interpolates seek
// client-side (1-second timer in player.ts). Including seek causes unnecessary
// broadcasts when seek is the only field that drifted since the last broadcast.
var stateCompareKeys = []string{
	"status", "position", "title", "artist", "album",
	"volume", "duration", "random", "repeat", "repeatSingle",
	"samplerate", "bitdepth", "trackType",
}

// seekResyncToleranceMs is how far MPD's reported position may deviate from
// the position a dead-reckoning client is predicting before we force a resync
// broadcast. Clients advance seek locally between broadcasts, so a
// discontinuity — restarting the current track, scrubbing, or MPD applying a
// seek requested by another client — is invisible to them unless the server
// notices the jump. 2s is wider than any legitimate jitter between the 1.5s
// watcher tick and MPD's own clock, and tight enough that a wrong progress
// bar never survives long enough to be seen.
const seekResyncToleranceMs = 2000

// seekMaxStaleInterval caps how long a *playing* client may go without an
// authoritative seek value. This bounds client-side timer drift — browser
// background-tab throttling, iOS Task.sleep slippage — which the server
// cannot observe and therefore cannot predict away.
const seekMaxStaleInterval = 5 * time.Second

// now returns the server's clock, defaulting to time.Now when unset so the
// zero-value Server used across the tests keeps working.
func (s *Server) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// seekMillis extracts the seek field as milliseconds. GetState writes an int,
// but the map is untyped and a JSON round-trip yields float64.
func seekMillis(state map[string]interface{}) (int, bool) {
	switch v := state["seek"].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	default:
		return 0, false
	}
}

// seekWithinPrediction reports whether the new state's seek matches what
// clients would have dead-reckoned since the last broadcast. Returning false
// forces a broadcast so clients can re-anchor.
//
// Caller must hold lastBroadcastMu.
func (s *Server) seekWithinPrediction(state map[string]interface{}) bool {
	if !s.lastBroadcastHasSeek {
		return false
	}
	newSeek, ok := seekMillis(state)
	if !ok {
		// No seek to reconcile (e.g. stopped with no track loaded).
		return true
	}

	status, _ := s.lastBroadcastState["status"].(string)
	playing := status == "play"
	elapsed := s.now().Sub(s.lastBroadcastSeekAt)

	// Only playing clients are advancing a local clock, so only they need a
	// periodic re-anchor. Heart-beating while paused would be pure churn.
	if playing && elapsed >= seekMaxStaleInterval {
		return false
	}

	predicted := s.lastBroadcastSeekMs
	if playing {
		predicted += int(elapsed.Milliseconds())
	}

	diff := newSeek - predicted
	if diff < 0 {
		diff = -diff
	}
	return diff <= seekResyncToleranceMs
}

// isStateSame returns true if the new state matches the last broadcast state
// on all key fields *and* its seek value is still consistent with what
// clients are predicting locally.
func (s *Server) isStateSame(state map[string]interface{}) bool {
	s.lastBroadcastMu.Lock()
	defer s.lastBroadcastMu.Unlock()

	if s.lastBroadcastState == nil {
		return false
	}

	for _, key := range stateCompareKeys {
		newVal, newOk := state[key]
		oldVal, oldOk := s.lastBroadcastState[key]
		if newOk != oldOk {
			return false
		}
		if newOk && newVal != oldVal {
			return false
		}
	}
	return s.seekWithinPrediction(state)
}

// saveLastState stores a copy of the state for future diffing.
func (s *Server) saveLastState(state map[string]interface{}) {
	s.lastBroadcastMu.Lock()
	defer s.lastBroadcastMu.Unlock()

	s.lastBroadcastState = make(map[string]interface{}, len(stateCompareKeys))
	for _, key := range stateCompareKeys {
		if v, ok := state[key]; ok {
			s.lastBroadcastState[key] = v
		}
	}

	// Anchor the seek clients are about to receive, so the next diff can tell
	// "position advanced with the wall clock" from "position jumped".
	s.lastBroadcastSeekMs, s.lastBroadcastHasSeek = seekMillis(state)
	s.lastBroadcastSeekAt = s.now()
}

// BroadcastQueue sends queue to all connected clients.
func (s *Server) BroadcastQueue() {
	queue, err := s.playerService.GetQueue()
	if err != nil {
		log.Error().Err(err).Msg("Failed to get queue for broadcast")
		return
	}

	s.io.Emit("pushQueue", queue)
}

// watcherTickerInterval is the period at which the MPD watcher re-broadcasts
// state as a defense-in-depth fallback for missed gompd subsystem events.
// 1.5s is short enough that a missed "play→pause" event is recovered before a
// human notices, and the existing isStateSame() diff means steady-state cost
// is one MPD `status` query every tick + zero socket emits.
const watcherTickerInterval = 1500 * time.Millisecond

// watcherLoopHooks is the set of side-effects the watcher loop performs.
// Extracted as a struct so the loop can be exercised in tests with stubs in
// place of the real debouncer / database-update / state-broadcast paths.
type watcherLoopHooks struct {
	onSubsystem func(subsystem string)   // run for non-database MPD subsystem events
	onDatabase  func()                   // run for the "database" subsystem (cache rebuild)
	onTick      func(subsystemSeen bool) // run on each ticker tick; subsystemSeen reports whether any non-database event arrived since the previous tick
}

// runWatcherLoop is the testable core of StartMPDWatcher. It selects on three
// channels:
//
//   - ctx.Done() — clean shutdown
//   - events     — MPD subsystem events from gompd (closed when the watcher dies)
//   - tickerC    — periodic ticks driving the defense-in-depth state re-broadcast
//
// `subsystemSeen` is true when at least one non-database event arrived since
// the last tick. It is reset to false after each tick is delivered to
// hooks.onTick, so the next tick reflects only the new window.
func runWatcherLoop(ctx context.Context, events <-chan string, tickerC <-chan time.Time, hooks watcherLoopHooks) {
	subsystemSeen := false
	for {
		select {
		case <-ctx.Done():
			log.Info().Msg("MPD watcher stopped")
			return
		case subsystem, ok := <-events:
			if !ok {
				log.Warn().Msg("MPD watcher channel closed")
				return
			}
			log.Debug().Str("subsystem", subsystem).Msg("MPD subsystem changed")
			if subsystem == "database" {
				if hooks.onDatabase != nil {
					hooks.onDatabase()
				}
				continue
			}
			if hooks.onSubsystem != nil {
				hooks.onSubsystem(subsystem)
			}
			subsystemSeen = true
		case <-tickerC:
			if hooks.onTick != nil {
				hooks.onTick(subsystemSeen)
			}
			subsystemSeen = false
		}
	}
}

// handleTickerTick runs on every watcher-ticker tick. If a state broadcast
// actually fires AND no MPD subsystem event arrived since the last tick, the
// ticker just recovered a missed event — increment the counter and surface it
// via pushDiagnostics so a non-zero value is visible in production.
func (s *Server) handleTickerTick(subsystemSeen bool) {
	emitted := s.broadcastStateOnce()
	if !emitted {
		return
	}
	if subsystemSeen {
		// State changed AND a subsystem event explained it — normal path.
		return
	}
	// State changed but no subsystem event in this tick window: the ticker
	// recovered a missed update.
	count := s.tickerRecoveredBroadcasts.Add(1)
	log.Warn().
		Int64("count", count).
		Msg("ticker recovered a missed MPD state update")
	if s.io != nil {
		s.io.Emit("pushDiagnostics", map[string]interface{}{
			"event":                     "tickerRecoveredBroadcast",
			"tickerRecoveredBroadcasts": count,
		})
	}
}

// TickerRecoveredBroadcasts returns the running count of state broadcasts
// that the 1.5s watcher ticker emitted in tick windows where no MPD subsystem
// event arrived. A non-zero value means the gompd watcher is missing events.
func (s *Server) TickerRecoveredBroadcasts() int64 {
	return s.tickerRecoveredBroadcasts.Load()
}

// StartMPDWatcher starts watching MPD for changes and broadcasts updates.
// Uses a debouncer to collapse rapid events (e.g., volume knob) into single
// broadcasts, plus a periodic state-broadcast ticker as a defense-in-depth
// fallback for any subsystem events the gompd watcher might drop without
// erroring (see C1.0 reconnect-on-error and C1.1 ticker fallback).
func (s *Server) StartMPDWatcher(ctx context.Context) error {
	subsystems := []string{"player", "mixer", "playlist", "options", "database"}
	events, err := s.mpdClient.Watch(subsystems...)
	if err != nil {
		return err
	}

	debouncer := NewBroadcastDebouncer(100*time.Millisecond, s.BroadcastState, s.BroadcastQueue)
	ticker := time.NewTicker(watcherTickerInterval)

	hooks := watcherLoopHooks{
		onSubsystem: debouncer.Trigger,
		onDatabase:  s.handleDatabaseUpdate,
		onTick:      s.handleTickerTick,
	}

	go func() {
		defer debouncer.Stop()
		defer ticker.Stop()
		log.Info().
			Strs("subsystems", subsystems).
			Dur("ticker_interval", watcherTickerInterval).
			Msg("MPD watcher started")
		runWatcherLoop(ctx, events, ticker.C, hooks)
	}()

	return nil
}

// handleDatabaseUpdate handles MPD database changes by rebuilding the library cache.
func (s *Server) handleDatabaseUpdate() {
	if s.cachedService == nil {
		return
	}

	log.Info().Msg("MPD database updated, rebuilding library cache")

	go func() {
		if err := s.cachedService.RebuildCache(); err != nil {
			log.Error().Err(err).Msg("Failed to rebuild cache after database update")
			return
		}
		runtime.GC() // Release memory after cache rebuild
		s.broadcastCacheUpdated()
		s.triggerEnrichment()
	}()
}

// ServeHTTP implements http.Handler for the Socket.io server.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.io.ServeHandler(nil).ServeHTTP(w, r)
}

// InitializeCache checks if the cache is empty and triggers a background rebuild if needed.
// This should be called after the server is created to ensure the cache is populated.
func (s *Server) InitializeCache() {
	// Run the album-artwork backfill before anything else. This recovers
	// any orphan album.artwork_id rows from a pre-2026-05-27 build, so the
	// subsequent enrichment worker doesn't re-fetch artwork that's already
	// on disk. Cheap (<100ms for ~100 albums), idempotent, safe on every
	// startup.
	if s.cacheDAO != nil {
		dataDir := os.ExpandEnv("$HOME/stellar-backend/data")
		if n, err := cache.BackfillAlbumArtwork(s.cacheDAO, filepath.Join(dataDir, "cache")); err != nil {
			log.Warn().Err(err).Msg("Album artwork backfill failed; continuing")
		} else if n > 0 {
			log.Info().Int("repaired", n).Msg("Album artwork backfill repaired orphan rows on startup")
		}

		// Re-key ARTIST artwork rows from their raw (pre-collapse) name
		// identity onto the ARTIST-01 collapsed identity (Plan 02-02), so
		// artwork already fetched keeps resolving after the collapse ships
		// (D-07/D-12) instead of orphaning and re-fetching. Pure local-DB
		// operation, no network I/O, idempotent, safe on every startup.
		if report, err := cache.MigrateArtistArtwork(s.cacheDAO, false); err != nil {
			log.Warn().Err(err).Msg("Artist artwork migration failed; continuing")
		} else if report.Rekeyed > 0 {
			log.Info().Int("rekeyed", report.Rekeyed).Msg("Artist artwork migration re-keyed rows onto collapsed identity on startup")
		}
	}

	// Start enrichment worker
	if s.enrichmentHandlers != nil {
		s.enrichmentHandlers.Initialize()
	}

	if s.cachedService == nil {
		return
	}

	stats, err := s.cachedService.GetCacheStatus()
	if err != nil {
		log.Warn().Err(err).Msg("Failed to get cache status for initialization")
		return
	}

	// If cache is empty, trigger a background build
	if stats.AlbumCount == 0 && stats.ArtistCount == 0 {
		log.Info().Msg("Library cache is empty, triggering background build")
		go func() {
			if err := s.cachedService.RebuildCache(); err != nil {
				log.Error().Err(err).Msg("Background cache rebuild failed")
				return
			}
			runtime.GC() // Release memory after initial cache build
			s.broadcastCacheUpdated()
			s.triggerEnrichment()
		}()
	} else {
		log.Info().
			Int("albums", stats.AlbumCount).
			Int("artists", stats.ArtistCount).
			Msg("Library cache loaded from disk")
		s.triggerEnrichment()
	}
}

// triggerEnrichment queues missing artwork for enrichment.
func (s *Server) triggerEnrichment() {
	if s.enrichmentHandlers != nil {
		s.enrichmentHandlers.QueueMissingArtwork()
	}
}

// broadcastCacheUpdated broadcasts cache update event to all clients.
func (s *Server) broadcastCacheUpdated() {
	stats, err := s.cachedService.GetCacheStatus()
	if err != nil {
		log.Warn().Err(err).Msg("Failed to get cache status after rebuild")
		return
	}
	log.Info().
		Int("albums", stats.AlbumCount).
		Int("artists", stats.ArtistCount).
		Int("tracks", stats.TrackCount).
		Msg("Library cache built successfully")

	event := map[string]interface{}{
		"timestamp":   stats.LastUpdated.Format("2006-01-02T15:04:05Z07:00"),
		"albumCount":  stats.AlbumCount,
		"artistCount": stats.ArtistCount,
		"trackCount":  stats.TrackCount,
	}
	s.io.Emit("library:cache:updated", event)
}

// ArtistArtworkInfo contains artist artwork information for HTTP serving.
type ArtistArtworkInfo struct {
	IsURL bool
	URL   string
	Data  []byte
}

// GetArtistArtwork retrieves artist artwork by ID or name.
// Returns artwork info for HTTP serving, or nil if not found.
// GetAlbumArtworkByTrackPath looks up cached album artwork by the track's URI path.
// This enables serving album art even when the NAS is offline, using previously cached artwork.
// Returns the artwork data and mime type, or nil if not found.
func (s *Server) GetAlbumArtworkByTrackPath(trackPath string) ([]byte, string) {
	if s.cacheDAO == nil {
		return nil, ""
	}

	// Find album whose first_track matches this path
	album, err := s.cacheDAO.FindAlbumByFirstTrack(trackPath)
	if err != nil || album == nil {
		return nil, ""
	}

	// Try to find cached artwork file on disk using the album ID
	cacheDir := os.ExpandEnv("$HOME/stellar-backend/data/cache/artwork/albums")
	extensions := []string{".jpg", ".jpeg", ".png", ".webp"}
	for _, ext := range extensions {
		filePath := filepath.Join(cacheDir, album.ID+ext)
		data, err := os.ReadFile(filePath)
		if err == nil && len(data) > 0 {
			mimeType := artwork.DetectMimeType(data)
			log.Debug().
				Str("trackPath", trackPath).
				Str("albumID", album.ID).
				Str("albumTitle", album.Title).
				Str("filePath", filePath).
				Msg("Serving album artwork from enrichment cache")
			return data, mimeType
		}
	}

	return nil, ""
}

// isArtworkRedirectURL reports whether an artwork.file_path value should be
// served via HTTP 302 redirect rather than read from local disk. It covers
// external URLs (Deezer/MusicBrainz hotlinks) and same-server fallback paths
// like "/albumart?path=<track-uri>" that the first-album-fallback enrichment
// branch writes when both MusicBrainz and Deezer lookups fail.
func isArtworkRedirectURL(filePath string) bool {
	return strings.HasPrefix(filePath, "http") ||
		strings.HasPrefix(filePath, "/albumart?")
}

func (s *Server) GetArtistArtwork(artistID, artistName string) *ArtistArtworkInfo {
	if s.cacheDAO == nil {
		return nil
	}

	var artwork *cache.CachedArtwork
	var err error

	// Try by ID first
	if artistID != "" {
		artwork, err = s.cacheDAO.GetArtworkByArtist(artistID)
		if err != nil {
			log.Debug().Err(err).Str("artistID", artistID).Msg("Failed to get artist artwork by ID")
		}
	}

	// If not found by ID and we have a name, try to find the artist first
	if artwork == nil && artistName != "" {
		// Query artists to find by name
		artists, _, err := s.cacheDAO.QueryArtists(artistName, cache.Pagination{Limit: 1, Offset: 0})
		if err == nil && len(artists) > 0 {
			artwork, _ = s.cacheDAO.GetArtworkByArtist(artists[0].ID)
		}
	}

	if artwork == nil || artwork.FilePath == "" {
		return nil
	}

	// Redirect to the URL when file_path is an external link (Deezer/MusicBrainz)
	// or a same-server albumart-fallback path written by the first-album-fallback
	// enrichment branch (e.g. /albumart?path=<track-uri>).
	if isArtworkRedirectURL(artwork.FilePath) {
		return &ArtistArtworkInfo{
			IsURL: true,
			URL:   artwork.FilePath,
		}
	}

	// Read local file
	cacheDir := os.ExpandEnv("$HOME/stellar-backend/data/cache")
	filePath := artwork.FilePath
	if !strings.HasPrefix(filePath, "/") {
		filePath = cacheDir + "/artwork/artists/" + artistID + ".jpg"
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		log.Debug().Err(err).Str("path", filePath).Msg("Failed to read artist artwork file")
		return nil
	}

	return &ArtistArtworkInfo{
		IsURL: false,
		Data:  data,
	}
}

// Close closes the Socket.io server and cache database.
func (s *Server) Close() error {
	s.io.Close(nil)
	if s.enrichmentHandlers != nil {
		s.enrichmentHandlers.Close()
	}
	if s.cacheDB != nil {
		if err := s.cacheDB.Close(); err != nil {
			log.Warn().Err(err).Msg("Failed to close cache database")
		}
	}
	return nil
}

// Emit broadcasts an event with data to all connected Socket.IO clients.
// Used by the spectrum analyzer to push real-time FFT data.
func (s *Server) Emit(event string, data interface{}) {
	s.io.Emit(event, data)
}
