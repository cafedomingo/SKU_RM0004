package screen

import (
	"testing"

	"github.com/cafedomingo/SKU_RM0004/internal/st7735"
	"github.com/cafedomingo/SKU_RM0004/internal/sysinfo"
)

// Below the separator both screens are two columns. Their gutters must be
// wide enough that DiffRegions sends each column as its own region instead
// of resending the gutter; see "Diffing" in internal/st7735/README.md.
func TestColumnsDiffSeparately(t *testing.T) {
	tests := []struct {
		name   string
		screen func(sysinfo.Collector) Screen
		sepY   int
	}{
		{"dashboard", func(c sysinfo.Collector) Screen { return &dashboardScreen{collector: c} }, 30},
		{"sparkline", func(c sysinfo.Collector) Screen { return &sparklineScreen{collector: c} }, sepY},
	}
	// Empty vs full bars and graphs, so changed pixels reach both gutter edges.
	render := func(screen func(sysinfo.Collector) Screen, pct float64) *st7735.Framebuffer {
		m := defaultMock()
		m.CPU, m.RAM, m.Disk, m.Temp = pct, pct, pct, pct
		s := screen(m)
		for range SparklineHistory {
			s.Update(defaultCfg())
		}
		return s.Buffer()
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var left, right bool
			for _, r := range st7735.DiffRegions(render(tt.screen, 0), render(tt.screen, 100)) {
				if r.Y <= tt.sepY {
					continue
				}
				left = left || r.X+r.W <= st7735.Width/2
				right = right || r.X >= st7735.Width/2
				if r.X < st7735.Width/2 && r.X+r.W > st7735.Width/2 {
					t.Errorf("region %+v spans both columns", r)
				}
			}
			if !left || !right {
				t.Errorf("want changed regions in both columns, got left=%v right=%v", left, right)
			}
		})
	}
}
