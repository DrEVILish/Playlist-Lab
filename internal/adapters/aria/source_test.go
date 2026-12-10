package aria

import "testing"

// chartIDFromURL derives the stored playlist ID from the chart URL.
func TestChartIDFromURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want string
	}{
		{"simple path", "https://www.aria.com.au/charts/singles-chart", "charts-singles-chart"},
		{"trailing slash trimmed", "https://www.aria.com.au/charts/singles-chart/", "charts-singles-chart"},
		{"query string stripped", "https://www.aria.com.au/charts/singles-chart?week=1", "charts-singles-chart"},
		{"root path", "https://www.aria.com.au/", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := chartIDFromURL(tt.url); got != tt.want {
				t.Errorf("chartIDFromURL(%q) = %q, want %q", tt.url, got, tt.want)
			}
		})
	}
}

func TestParseChartReadsTitleArtistPairsInOrder(t *testing.T) {
	page := `<h1>
            ARIA <span><button> Top 50 Singles</button></span> for <br />
            week of <span><button>7 December 2026</button></span>
        </h1>
<div class="c-chart-item is-selected"><span>1</span>
 <p><a class="c-chart-item__title">Babydoll</a></p>
 <p><a class="c-chart-item__artist">Jamie Miller</a></p></div>
<div class="c-chart-item"><span>2</span>
 <p><a class="c-chart-item__title">Stayin&#39; Alive</a></p>
 <p><a class="c-chart-item__artist">Justice, Tame Impala &amp; SZA</a></p></div>`
	name, tracks, err := parseChart(page)
	if err != nil {
		t.Fatal(err)
	}
	if name != "ARIA Top 50 Singles for week of 7 December 2026" {
		t.Errorf("name = %q", name)
	}
	want := [][2]string{{"Babydoll", "Jamie Miller"}, {"Stayin' Alive", "Justice, Tame Impala & SZA"}}
	if len(tracks) != len(want) {
		t.Fatalf("got %d tracks, want %d: %+v", len(tracks), len(want), tracks)
	}
	for i, w := range want {
		if tracks[i].Title != w[0] || tracks[i].Artist != w[1] {
			t.Errorf("track %d = %q / %q, want %q / %q", i, tracks[i].Title, tracks[i].Artist, w[0], w[1])
		}
	}
}

func TestParseChartRejectsChangedLayout(t *testing.T) {
	if _, _, err := parseChart(`<h1>ARIA</h1><div>no chart items</div>`); err == nil {
		t.Fatal("expected an error for a page with no chart entries")
	}
	if _, _, err := parseChart(`<a class="c-chart-item__title">A</a>`); err == nil {
		t.Fatal("expected an error when titles and artists don't pair up")
	}
}
