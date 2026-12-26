package app

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"

	"github.com/glandais/bosun/internal/model"
	"github.com/glandais/bosun/internal/source"
	"github.com/glandais/bosun/internal/status"
)

// list runs "bosun ls" and returns the exit code.
func list(ctx context.Context, hosts []model.Host, match source.MatchFunc, stdout, stderr io.Writer, rep *status.Reporter) int {
	rep.Report(status.Working, "Listing containers")
	type result struct {
		cs  []*model.Container
		err error
	}
	results := make([]result, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Go(func() {
			cs, err := listSource(ctx, h, match, source.DefaultConnectTimeout)
			results[i] = result{cs, err}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return 0
	}

	order := map[string]int{}
	var rows []*model.Container
	code, failed := 0, 0
	for i, r := range results {
		order[hosts[i].Name] = i
		if r.err != nil {
			msg := strings.TrimPrefix(strings.TrimSpace(r.err.Error()), hosts[i].Target+": ")
			_, _ = fmt.Fprintf(stderr, "bosun: %s: %s\n", hosts[i].Name, msg)
			code = 1
			failed++
			continue
		}
		rows = append(rows, r.cs...)
	}
	if failed > 0 {
		rep.Report(status.Error, fmt.Sprintf("%d of %s failed", failed, plural(len(hosts), "host")))
	}
	// Grouped by stack, then service, host and name; containers without a
	// stack come last.
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if (a.Stack == model.NoStack) != (b.Stack == model.NoStack) {
			return b.Stack == model.NoStack
		}
		if a.Stack != b.Stack {
			return a.Stack < b.Stack
		}
		if a.Service != b.Service {
			return a.Service < b.Service
		}
		if order[a.Host] != order[b.Host] {
			return order[a.Host] < order[b.Host]
		}
		return a.Name < b.Name
	})

	if len(rows) == 0 {
		if code == 0 {
			_, _ = fmt.Fprintln(stderr, "bosun: no matching running container")
		}
		return code
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "HOST\tSTACK\tSERVICE\tCONTAINER\tID\tIMAGE")
	for _, c := range rows {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", c.Host, c.Stack, c.Service, c.Name, c.ShortID(), c.Image)
	}
	if err := tw.Flush(); err != nil && !isBrokenPipe(err) {
		_, _ = fmt.Fprintf(stderr, "bosun: %v\n", err)
		rep.Report(status.Error, err.Error())
		return 1
	}
	return code
}
