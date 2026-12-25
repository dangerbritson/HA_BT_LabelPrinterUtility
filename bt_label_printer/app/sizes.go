package main

// Label stock sizes selectable on the web page. "custom" uses label_width_mm / label_height_mm.
const sizeCustom = "custom"

type labelSize struct {
	ID   string  `json:"id"`
	Name string  `json:"name"`
	W    float64 `json:"-"`
	H    float64 `json:"-"`
}

var labelSizes = []labelSize{
	{"1.5x0.5", "1.5 × 0.5 in (38 × 13 mm)", 38.1, 12.7},
	{"2x1", "2 × 1 in (51 × 25 mm)", 50.8, 25.4},
	{"2.25x1.25", "2.25 × 1.25 in (57 × 32 mm)", 57.15, 31.75},
	{"2x2", "2 × 2 in (51 × 51 mm)", 50.8, 50.8},
	{"3x2", "3 × 2 in (76 × 51 mm)", 76.2, 50.8},
	{"4x6", "4 × 6 in (102 × 152 mm)", 101.6, 152.4},
	{sizeCustom, "Custom (from the app settings)", 0, 0},
}

func validSize(id string) bool {
	for _, s := range labelSizes {
		if s.ID == id {
			return true
		}
	}
	return false
}

// sizeMM returns the dimensions of a size; unknown ids and "custom" use the given fallback.
func sizeMM(id string, w, h float64) (float64, float64) {
	for _, s := range labelSizes {
		if s.ID == id && s.W > 0 {
			return s.W, s.H
		}
	}
	return w, h
}

// marginMM keeps the margin small on short labels so there is room to print.
func marginMM(margin, heightMM float64) float64 {
	if heightMM < 20 && margin > 1 {
		return 1
	}
	return margin
}
