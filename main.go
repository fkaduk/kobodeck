package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"
)

var (
	configFileFlag = flag.String("config", "", "path to the configuration file")
	checkFlag      = flag.Bool("check", false, "validate config and show what would be synced, then exit")
	// release builds replace this with -ldflags=-X.
	buildVersion = "dev"
)

const (
	defaultConfigPath = "/mnt/onboard/.adds/kobodeck/kobodeck.toml"
)

type app struct {
	cfg              appConfig
	readeck          readeckClient
	nickel           nickelLibrary
	nickelStatusPath string
}

// acquireLock acquires an exclusive non-blocking flock on path.
// Returns an error if another instance is already running.
func acquireLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		var owner [256]byte
		n, readErr := f.ReadAt(owner[:], 0)
		ownerDetails := strings.TrimSpace(string(owner[:n]))
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			ownerDetails = "unavailable: " + readErr.Error()
		}
		lockErr := errors.New("already running")
		if ownerDetails != "" {
			lockErr = fmt.Errorf("already running; recorded lock owner: %s", ownerDetails)
		}
		return nil, errors.Join(lockErr, f.Close())
	}
	if err := f.Truncate(0); err != nil {
		return nil, errors.Join(fmt.Errorf("clear lock owner record: %w", err), syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close())
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, errors.Join(fmt.Errorf("seek lock owner record: %w", err), syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close())
	}
	ownerRecord := fmt.Sprintf("pid=%d started=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano))
	if _, err := f.WriteString(ownerRecord); err != nil {
		return nil, errors.Join(fmt.Errorf("write lock owner record: %w", err), syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close())
	}
	if err := f.Sync(); err != nil {
		return nil, errors.Join(fmt.Errorf("sync lock owner record: %w", err), syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close())
	}
	return f, nil
}

func newApp(cfg appConfig) app {
	client := &http.Client{
		Timeout: time.Duration(cfg.Server.Timeout) * time.Second,
	}
	readeck := newReadeckClient(client, cfg.Server, cfg.Log.Verbose)
	return app{
		cfg:              cfg,
		readeck:          readeck,
		nickel:           nickelDatabase{path: defaultNickelDBPath, verbose: cfg.Log.Verbose},
		nickelStatusPath: defaultNickelStatusPath,
	}
}

func main() {
	flag.Parse()

	configFile := defaultConfigPath
	if *configFileFlag != "" {
		configFile = *configFileFlag
	}
	logFile, err := setupLogging(configFile)
	if err != nil {
		log.Fatal(err)
	}
	defer closeWithWarning("log file", logFile)
	// The log file is opened before the lock so the lock outcome (including
	// "already running") is captured in the per-run file; the tradeoff is that
	// an instance losing the lock still creates a near-empty log file.
	lock, err := acquireLock(defaultLockFilePath)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("lock acquired pid=%d", os.Getpid())
	defer func() {
		if err := lock.Close(); err != nil {
			log.Printf("warning: close lock file: %v", err)
			return
		}
		log.Printf("lock released pid=%d", os.Getpid())
	}()
	log.Printf("loading config file %s", configFile)
	cfg, configErr := loadConfig(configFile)
	if errors.Is(configErr, os.ErrNotExist) && configFile == defaultConfigPath {
		log.Println("default config not found - uninstalling")
		if err := uninstallApplication(os.Args[0]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if configErr != nil {
		log.Fatal(fmt.Errorf("invalid configuration: %w", configErr))
	}
	err = cfg.validate()
	if err != nil {
		log.Fatal(fmt.Errorf("invalid configuration: %w", err))
	}
	err = removeOldLogs(logFile.Name(), cfg.Log.RetainedFiles)
	if err != nil {
		log.Fatal(fmt.Errorf("remove old log files: %w", err))
	}
	log.Printf(
		"kobodeck version %s loaded configuration from %s action=%q interface=%q",
		buildVersion, configFile, os.Getenv("ACTION"), os.Getenv("INTERFACE"))

	application := newApp(cfg)
	start := time.Now()
	defer func() {
		log.Printf("completed in %s", time.Since(start).Truncate(time.Millisecond))
	}()
	err = application.sync(*checkFlag)
	if err != nil {
		log.Fatal(err)
	}
}
