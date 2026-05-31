package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ─── ANSI Colors ───────────────────────────────────────────────────────────────

const (
	boldGreen  = "\033[1;32m"
	boldYellow = "\033[1;33m"
	boldRed    = "\033[1;31m"
	boldBlue   = "\033[1;34m"
	boldCyan   = "\033[1;36m"
	boldWhite  = "\033[1;37m"
	dimWhite   = "\033[2;37m"
	reset      = "\033[0m"
)

// ─── Regexes ───────────────────────────────────────────────────────────────────

var (
	x8ParamRegex = regexp.MustCompile(`(?:GET|POST)\s+\S+\s+%\s+(.+)`)
	cleanupRegex = regexp.MustCompile(`%+$`)
	x8FoundRegex = regexp.MustCompile(`\[\+\]\s+(\w[\w\-.]*)`)
	// characters not safe for filenames
	unsafeChars = regexp.MustCompile(`[^\w\.\-]`)
)

// ─── Config ────────────────────────────────────────────────────────────────────

type Config struct {
	URL      string
	URLFile  string
	OutDir   string // directory; each URL gets its own file inside
	Wordlist string
	Silent   bool
	KeepTemp bool
	Threads  int
	Timeout  int
	NoX8     bool
	NoFall   bool
}

// ─── State ─────────────────────────────────────────────────────────────────────

var (
	tempFiles []string
	tempMu    sync.Mutex
	printMu   sync.Mutex
)

// ─── Cleanup ───────────────────────────────────────────────────────────────────

func registerTemp(path string) {
	tempMu.Lock()
	tempFiles = append(tempFiles, path)
	tempMu.Unlock()
}

func cleanup() {
	tempMu.Lock()
	defer tempMu.Unlock()
	for _, f := range tempFiles {
		os.Remove(f)
	}
}

// ─── Printing ──────────────────────────────────────────────────────────────────

func printf(format string, args ...interface{}) {
	printMu.Lock()
	fmt.Printf(format, args...)
	printMu.Unlock()
}

func printInfo(msg string)    { printf("%s[*]%s %s\n", boldBlue, reset, msg) }
func printSuccess(msg string) { printf("%s[+]%s %s\n", boldGreen, reset, msg) }
func printWarning(msg string) { printf("%s[!]%s %s\n", boldYellow, reset, msg) }
func printError(msg string)   { printf("%s[-]%s %s\n", boldRed, reset, msg) }
func printStep(msg string)    { printf("%s[>]%s %s\n", boldCyan, reset, msg) }

func printBanner() {
	banner := `
╔══════════════════════════════════════════════════╗
║          nice_params  —  Parameter Hunter         ║
║        fallparams  ×  x8  ⟶  max coverage        ║
╚══════════════════════════════════════════════════╝`
	printf("%s%s%s\n\n", boldBlue, banner, reset)
}

func printSep() {
	printf("%s%s%s\n", dimWhite, strings.Repeat("─", 50), reset)
}

// ─── Output File Naming ────────────────────────────────────────────────────────

// urlToFilename turns https://sub.example.com/path?x=1 → sub.example.com.txt
// If there's a path, it's appended: sub.example.com_path.txt
func urlToFilename(rawURL, outDir string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		// fallback: sanitize the whole URL
		safe := unsafeChars.ReplaceAllString(rawURL, "_")
		return filepath.Join(outDir, safe+".txt")
	}

	host := parsed.Hostname()
	path := strings.Trim(parsed.Path, "/")

	var name string
	if path == "" {
		name = host
	} else {
		// replace path separators with underscores, keep it short
		cleanPath := unsafeChars.ReplaceAllString(path, "_")
		name = host + "_" + cleanPath
	}

	return filepath.Join(outDir, name+".txt")
}

// ─── Param Helpers ─────────────────────────────────────────────────────────────

func cleanParam(p string) string {
	p = cleanupRegex.ReplaceAllString(p, "")
	p = strings.ReplaceAll(p, "payload%", "payload")
	p = strings.TrimSpace(p)
	return p
}

func readParams(filename string) ([]string, error) {
	content, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var out []string
	sc := bufio.NewScanner(strings.NewReader(string(content)))
	for sc.Scan() {
		p := cleanParam(sc.Text())
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

func writeParams(filename string, params []string) error {
	f, err := os.Create(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	for _, p := range params {
		fmt.Fprintln(w, p)
	}
	return w.Flush()
}

// writeURLParamFile writes params to a per-URL output file, deduplicating against
// anything already in it (safe to call multiple times).
var fileMu sync.Mutex

func writeURLParamFile(outFile string, newParams []string) (int, error) {
	fileMu.Lock()
	defer fileMu.Unlock()

	existing, _ := readParams(outFile)
	seen := make(map[string]bool, len(existing))
	for _, p := range existing {
		seen[p] = true
	}

	var fresh []string
	for _, p := range newParams {
		p = cleanParam(p)
		if p != "" && !seen[p] {
			seen[p] = true
			fresh = append(fresh, p)
			existing = append(existing, p)
		}
	}

	if len(fresh) == 0 {
		return 0, nil
	}

	// Append fresh ones
	f, err := os.OpenFile(outFile, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0644)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	for _, p := range fresh {
		fmt.Fprintln(f, p)
	}
	return len(fresh), nil
}

// ─── Command Runners ───────────────────────────────────────────────────────────

func runWithTimeout(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func runSilentWithTimeout(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.Run()
}

// ─── fallparams ────────────────────────────────────────────────────────────────

func runFallparams(ctx context.Context, rawURL, tmpParamFile string, silent bool) ([]string, error) {
	if !silent {
		printStep(fmt.Sprintf("fallparams → %s", rawURL))
	}

	var err error
	if silent {
		err = runSilentWithTimeout(ctx, "fallparams", "-u", rawURL, "--silent")
	} else {
		_, err = runWithTimeout(ctx, "fallparams", "-u", rawURL, "--silent")
	}

	const fallOut = "parameters.txt"
	var params []string

	if _, statErr := os.Stat(fallOut); statErr == nil {
		params, _ = readParams(fallOut)
		if fallOut != tmpParamFile {
			content, _ := os.ReadFile(fallOut)
			os.WriteFile(tmpParamFile, content, 0644) //nolint
			os.Remove(fallOut)
		}
	}

	if err != nil && !silent {
		printWarning(fmt.Sprintf("fallparams returned non-zero: %v", err))
	}

	if !silent {
		if len(params) > 0 {
			printSuccess(fmt.Sprintf("fallparams: %d params → %s", len(params), strings.Join(params, ", ")))
		} else {
			printInfo("fallparams: no params found")
		}
	}
	return params, nil
}

// ─── x8 ───────────────────────────────────────────────────────────────────────

func extractX8Params(content string) []string {
	seen := make(map[string]bool)
	var out []string

	addParam := func(p string) {
		p = cleanParam(p)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}

	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		line := sc.Text()
		if m := x8ParamRegex.FindStringSubmatch(line); len(m) > 1 {
			for _, part := range strings.Split(m[1], ",") {
				addParam(strings.TrimSpace(part))
			}
			continue
		}
		if m := x8FoundRegex.FindStringSubmatch(line); len(m) > 1 {
			addParam(m[1])
		}
	}
	return out
}

func runX8(ctx context.Context, rawURL, wordlist, tmpParamFile string, silent bool) ([]string, error) {
	if !silent {
		printStep(fmt.Sprintf("x8 → %s", rawURL))
	}

	if _, err := os.Stat(wordlist); os.IsNotExist(err) {
		return nil, fmt.Errorf("wordlist not found: %s", wordlist)
	}

	tmpFile := filepath.Join(os.TempDir(), fmt.Sprintf("x8_%d_%d.txt", os.Getpid(), time.Now().UnixNano()))
	registerTemp(tmpFile)

	args := []string{"-u", rawURL, "-w", wordlist, "-X", "GET", "POST", "-o", tmpFile}

	var err error
	if silent {
		err = runSilentWithTimeout(ctx, "x8", args...)
	} else {
		_, err = runWithTimeout(ctx, "x8", args...)
	}

	if err != nil {
		if _, statErr := os.Stat(tmpFile); os.IsNotExist(statErr) {
			return nil, fmt.Errorf("x8 failed and produced no output: %v", err)
		}
		if !silent {
			printWarning(fmt.Sprintf("x8 exited non-zero (%v), still checking output...", err))
		}
	}

	content, readErr := os.ReadFile(tmpFile)
	if readErr != nil {
		return nil, fmt.Errorf("failed to read x8 output: %v", readErr)
	}

	params := extractX8Params(string(content))

	if !silent {
		if len(params) > 0 {
			printSuccess(fmt.Sprintf("x8: %d params → %s", len(params), strings.Join(params, ", ")))
		} else {
			printInfo("x8: no params found")
		}
	}
	return params, nil
}

// ─── URL Processor ─────────────────────────────────────────────────────────────

type Result struct {
	URL     string
	OutFile string // the per-URL output file
	Params  []string
	Err     error
}

func processURL(ctx context.Context, rawURL string, cfg *Config) Result {
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return Result{URL: rawURL, Err: fmt.Errorf("invalid URL (must start with http:// or https://)")}
	}

	outFile := urlToFilename(rawURL, cfg.OutDir)

	// Temp file used internally by fallparams/x8 during this run
	tmpParam := filepath.Join(os.TempDir(), fmt.Sprintf("nice_params_%d_%d.txt", os.Getpid(), time.Now().UnixNano()))
	registerTemp(tmpParam)
	os.WriteFile(tmpParam, []byte{}, 0644) //nolint

	toolCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.Timeout)*time.Second)
	defer cancel()

	var allParams []string
	seen := make(map[string]bool)

	add := func(params []string) {
		for _, p := range params {
			if !seen[p] {
				seen[p] = true
				allParams = append(allParams, p)
			}
		}
	}

	if !cfg.NoFall {
		params, _ := runFallparams(toolCtx, rawURL, tmpParam, cfg.Silent)
		add(params)
	}

	if !cfg.NoX8 {
		params, err := runX8(toolCtx, rawURL, cfg.Wordlist, tmpParam, cfg.Silent)
		if err != nil && !cfg.Silent {
			printError(fmt.Sprintf("x8: %v", err))
		}
		add(params)
	}

	return Result{URL: rawURL, OutFile: outFile, Params: allParams}
}

// ─── Multi-URL with worker pool ────────────────────────────────────────────────

func processURLFile(ctx context.Context, cfg *Config) error {
	f, err := os.Open(cfg.URLFile)
	if err != nil {
		return fmt.Errorf("cannot open URL file: %v", err)
	}
	defer f.Close()

	var urls []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		u := strings.TrimSpace(sc.Text())
		if u == "" || strings.HasPrefix(u, "#") {
			continue
		}
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			u = "https://" + u
		}
		urls = append(urls, u)
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("reading URL file: %v", err)
	}
	if len(urls) == 0 {
		return fmt.Errorf("no valid URLs found in %s", cfg.URLFile)
	}

	if !cfg.Silent {
		printInfo(fmt.Sprintf("Loaded %d URLs — %d worker(s) — output dir: %s", len(urls), cfg.Threads, cfg.OutDir))
		printSep()
	}

	jobs := make(chan string, len(urls))
	results := make(chan Result, len(urls))
	var successCount int64

	var wg sync.WaitGroup
	for i := 0; i < cfg.Threads; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for u := range jobs {
				results <- processURL(ctx, u, cfg)
			}
		}()
	}

	for _, u := range urls {
		jobs <- u
	}
	close(jobs)

	go func() {
		wg.Wait()
		close(results)
	}()

	processed := 0
	for res := range results {
		processed++
		if !cfg.Silent {
			printSep()
			printf("%s[%d/%d]%s %s\n", boldWhite, processed, len(urls), reset, res.URL)
		}
		if res.Err != nil {
			if !cfg.Silent {
				printError(res.Err.Error())
			}
			continue
		}

		atomic.AddInt64(&successCount, 1)

		if len(res.Params) > 0 {
			added, _ := writeURLParamFile(res.OutFile, res.Params)
			if !cfg.Silent {
				printf("    %s→%s %s\n", boldCyan, reset, res.OutFile)
				if added > 0 {
					printSuccess(fmt.Sprintf("%d unique params saved", added))
				}
			}
		} else if !cfg.Silent {
			printInfo("no params found")
		}
	}

	if !cfg.Silent {
		printSep()
		printf("\n")
		printSuccess(fmt.Sprintf("Done! %d/%d URLs succeeded", successCount, len(urls)))
		printSuccess(fmt.Sprintf("Results in: %s/", cfg.OutDir))
	}
	return nil
}

// ─── Main ──────────────────────────────────────────────────────────────────────

func main() {
	cfg := &Config{}

	flag.StringVar(&cfg.URL, "u", "", "Target URL (single)")
	flag.StringVar(&cfg.URL, "url", "", "Target URL (single, alias)")
	flag.StringVar(&cfg.URLFile, "f", "", "File with list of URLs (one per line)")
	flag.StringVar(&cfg.URLFile, "file", "", "File with list of URLs (alias)")
	flag.StringVar(&cfg.OutDir, "d", "params_out", "Output directory (one .txt file per URL)")
	flag.StringVar(&cfg.OutDir, "dir", "params_out", "Output directory (alias)")
	flag.StringVar(&cfg.Wordlist, "w", "", "Wordlist for x8 (default: ~/wordlist/param.txt)")
	flag.BoolVar(&cfg.Silent, "silent", false, "No terminal output (machine-friendly)")
	flag.BoolVar(&cfg.KeepTemp, "keep-temp", false, "Keep temporary files after exit")
	flag.IntVar(&cfg.Threads, "t", 5, "Concurrent workers (for -f mode)")
	flag.IntVar(&cfg.Timeout, "timeout", 300, "Per-tool timeout in seconds")
	flag.BoolVar(&cfg.NoX8, "no-x8", false, "Skip x8 (fallparams only)")
	flag.BoolVar(&cfg.NoFall, "no-fall", false, "Skip fallparams (x8 only)")

	flag.Usage = func() {
		printBanner()
		printf("%sUsage:%s\n", boldYellow, reset)
		printf("  nice_params -u <URL>                        Single URL\n")
		printf("  nice_params -f <file>                       Bulk URLs from file\n")
		printf("  nice_params -u <URL> -w <wordlist>          Custom wordlist for x8\n")
		printf("  nice_params -u <URL> -d results/            Custom output directory\n")
		printf("  nice_params -f urls.txt -t 10               10 concurrent workers\n")
		printf("  nice_params -u <URL> --no-x8                fallparams only\n")
		printf("  nice_params -u <URL> --no-fall              x8 only\n\n")
		printf("%sOutput:%s\n", boldYellow, reset)
		printf("  Each URL gets its own file: <dir>/<host>.txt\n")
		printf("  Example: https://api.example.com/v1 → params_out/api.example.com_v1.txt\n\n")
		printf("%sFlags:%s\n", boldYellow, reset)
		flag.PrintDefaults()
	}

	flag.Parse()

	// Default wordlist
	if cfg.Wordlist == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			printError("cannot determine home directory")
			os.Exit(1)
		}
		cfg.Wordlist = filepath.Join(home, "wordlist", "param.txt")
	}

	// Validation
	if cfg.URL == "" && cfg.URLFile == "" {
		printError("specify -u <URL> or -f <file>")
		flag.Usage()
		os.Exit(1)
	}
	if cfg.URL != "" && cfg.URLFile != "" {
		printError("use either -u or -f, not both")
		os.Exit(1)
	}
	if cfg.Threads < 1 {
		cfg.Threads = 1
	}

	// Ensure output directory exists
	if err := os.MkdirAll(cfg.OutDir, 0755); err != nil {
		printError(fmt.Sprintf("cannot create output dir %s: %v", cfg.OutDir, err))
		os.Exit(1)
	}

	// Graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		if !cfg.Silent {
			printf("\n%s[!]%s Interrupted — cleaning up…\n", boldYellow, reset)
		}
		cancel()
	}()

	if !cfg.KeepTemp {
		defer cleanup()
	}

	if !cfg.Silent {
		printBanner()
	}

	// ── Single URL ──
	if cfg.URL != "" {
		res := processURL(ctx, cfg.URL, cfg)
		if res.Err != nil {
			printError(res.Err.Error())
			os.Exit(1)
		}

		if len(res.Params) > 0 {
			added, _ := writeURLParamFile(res.OutFile, res.Params)
			if !cfg.Silent {
				printSep()
				printSuccess(fmt.Sprintf("Found %d unique params", added))
				printSuccess(fmt.Sprintf("Params: %s", strings.Join(res.Params, ", ")))
				printSuccess(fmt.Sprintf("Saved to: %s", res.OutFile))
			}
		} else if !cfg.Silent {
			printSep()
			printInfo("No params found")
		}
		return
	}

	// ── URL File ──
	if cfg.URLFile != "" {
		if err := processURLFile(ctx, cfg); err != nil {
			printError(err.Error())
			os.Exit(1)
		}
	}
}