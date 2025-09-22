package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Stats struct {
	Load        float64
	MemTotal    int64
	MemUsed     int64
	DiskTotal   int64
	DiskUsed    int64
	NetTotalBps int64
	NetUsedBps  int64
}

const (
	miB           = int64(1024 * 1024) // Для диска
	megabit       = int64(1_000_000)   // Для сети (бит)
	loadThresh    = 30.0
	memPctThresh  = 80.0
	diskPctThresh = 90.0
	netPctThresh  = 90.0
)

func main() {
	var (
		url      string
		interval time.Duration
		timeout  time.Duration
	)
	flag.StringVar(&url, "url", "http://srv.msk01.gigacorp.local/_stats", "URL эндпоинта статистики")
	flag.DurationVar(&interval, "interval", 5*time.Second, "Интервал опроса")
	flag.DurationVar(&timeout, "timeout", 3*time.Second, "Таймаут HTTP-запроса")
	flag.Parse()

	client := &http.Client{Timeout: timeout}

	// Корректное завершение по Ctrl+C
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	errorStreak := 0
	reportedForThisStreak := false

	pollOnce := func() {
		stats, err := fetchStats(ctx, client, url)
		if err != nil {
			errorStreak++
			if errorStreak >= 3 && !reportedForThisStreak {
				fmt.Println("Unable to fetch server statistic")
				reportedForThisStreak = true
			}
			return
		}
		// Успех — сброс
		errorStreak = 0
		reportedForThisStreak = false

		checkAndPrint(stats)
	}

	// Немедленный опрос при старте
	pollOnce()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pollOnce()
		}
	}
}

func fetchStats(ctx context.Context, client *http.Client, url string) (Stats, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Stats{}, err
	}
	req.Header.Set("Accept", "text/plain; charset=UTF-8")
	req.Header.Set("User-Agent", "resource-monitor/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return Stats{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return Stats{}, fmt.Errorf("unexpected status: %s", resp.Status)
	}

	body, err := readAll(resp.Body, 64*1024)
	if err != nil {
		return Stats{}, err
	}
	return parseStats(string(body))
}

func readAll(r io.Reader, limit int64) (string, error) {
	lr := io.LimitedReader{R: r, N: limit}
	sb := &strings.Builder{}
	sc := bufio.NewScanner(&lr)
	buf := make([]byte, 0, 64*1024)
	sc.Buffer(buf, int(limit))
	for sc.Scan() {
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(sc.Text())
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return strings.TrimSpace(sb.String()), nil
}

func parseStats(s string) (Stats, error) {
	line := strings.TrimSpace(s)
	parts := strings.Split(line, ",")
	if len(parts) != 7 {
		return Stats{}, fmt.Errorf("expected 7 values, got %d", len(parts))
	}
	trim := func(x string) string { return strings.TrimSpace(x) }

	var st Stats
	var err error

	if st.Load, err = strconv.ParseFloat(trim(parts[0]), 64); err != nil {
		return Stats{}, fmt.Errorf("invalid load: %w", err)
	}
	if st.MemTotal, err = parseInt64(trim(parts[1])); err != nil {
		return Stats{}, fmt.Errorf("invalid mem total: %w", err)
	}
	if st.MemUsed, err = parseInt64(trim(parts[2])); err != nil {
		return Stats{}, fmt.Errorf("invalid mem used: %w", err)
	}
	if st.DiskTotal, err = parseInt64(trim(parts[3])); err != nil {
		return Stats{}, fmt.Errorf("invalid disk total: %w", err)
	}
	if st.DiskUsed, err = parseInt64(trim(parts[4])); err != nil {
		return Stats{}, fmt.Errorf("invalid disk used: %w", err)
	}
	if st.NetTotalBps, err = parseInt64(trim(parts[5])); err != nil {
		return Stats{}, fmt.Errorf("invalid net total: %w", err)
	}
	if st.NetUsedBps, err = parseInt64(trim(parts[6])); err != nil {
		return Stats{}, fmt.Errorf("invalid net used: %w", err)
	}

	if st.MemTotal <= 0 || st.DiskTotal <= 0 || st.NetTotalBps <= 0 {
		return Stats{}, errors.New("totals must be positive")
	}
	if st.MemUsed < 0 || st.DiskUsed < 0 || st.NetUsedBps < 0 {
		return Stats{}, errors.New("used values must be non-negative")
	}
	if st.MemUsed > st.MemTotal || st.DiskUsed > st.DiskTotal || st.NetUsedBps > st.NetTotalBps {
		return Stats{}, errors.New("used must not exceed total")
	}

	return st, nil
}

func parseInt64(s string) (int64, error) {
	return strconv.ParseInt(s, 10, 64)
}

func checkAndPrint(st Stats) {
	// Load Average
	if st.Load > loadThresh {
		fmt.Println("Load Average is too high: " + strconv.FormatFloat(st.Load, 'f', -1, 64))
	}

	// Memory usage
	memPct := percent(st.MemUsed, st.MemTotal)
	if memPct > memPctThresh {
		fmt.Printf("Memory usage too high: %d%%\n", int(math.Round(memPct)))
	}

	// Disk usage
	diskPct := percent(st.DiskUsed, st.DiskTotal)
	if diskPct > diskPctThresh {
		freeMB := (st.DiskTotal - st.DiskUsed) / miB
		if freeMB < 0 {
			freeMB = 0
		}
		fmt.Printf("Free disk space is too low: %d Mb left\n", freeMB)
	}

	// Network usage
	netPct := percent(st.NetUsedBps, st.NetTotalBps)
	if netPct > netPctThresh {
		availBps := st.NetTotalBps - st.NetUsedBps
		if availBps < 0 {
			availBps = 0
		}
		availMbit := (availBps * 8) / megabit
		fmt.Printf("Network bandwidth usage high: %d Mbit/s available\n", availMbit)
	}
}

func percent(used, total int64) float64 {
	return float64(used) * 100.0 / float64(total)
}
