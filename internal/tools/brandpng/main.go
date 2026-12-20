//go:build tools

// Command brandpng renders the brand's icon, docs/brand/favicon.svg, to the
// PNG the emails of CactusFS carry inline (PLAN AT.4, ADR-0051 item 8):
// Gmail and Outlook show no SVG in a message, and a message names no remote
// image. It is not part of the product: the build tag `tools` keeps it out
// of every build and gate, and `make brand-png` runs it. The PNG it writes is
// committed, so a fresh clone needs nothing to build.
//
// It renders, it does not redraw: it reads the master file itself and
// paints the elements it holds - the rounded square of the ground and the
// stroked paths and circles of the mark - with their own coordinates,
// colours and stroke width. Strokes there have round caps and round joins,
// which makes a stroke exactly the points within half the stroke's width of
// its path; each pixel is the average of 16 x 16 samples of that geometry.
// It knows the subset of SVG the brand files use and refuses anything else,
// so a change of the master that it cannot render fails loudly. Standard
// library only.
//
//	go run -tags tools ./internal/tools/brandpng -in docs/brand/favicon.svg -size 96 \
//	    -out docs/brand/cactusfs-mail-mark.png -out internal/adapters/mail/brand/mark.png
//
// The paths are relative to, and confined to, the directory it runs in.
package main

import (
	"bytes"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"strconv"
	"strings"
)

// samples is the number of samples per pixel along each axis.
const samples = 16

// outputs is the -out flag: every file the PNG is written to.
type outputs []string

func (o *outputs) String() string { return strings.Join(*o, ",") }

func (o *outputs) Set(v string) error {
	*o = append(*o, v)
	return nil
}

func main() {
	in := flag.String("in", "docs/brand/favicon.svg", "the SVG master to render")
	size := flag.Int("size", 96, "the width and height of the PNG, in pixels")
	var outs outputs
	flag.Var(&outs, "out", "a PNG `file` to write; repeat the flag for copies")
	flag.Parse()
	if len(outs) == 0 || flag.NArg() != 0 || *size < 16 || *size > 1024 {
		fmt.Fprintln(os.Stderr, "usage: brandpng -in <svg> -size <16..1024> -out <png> [-out <png>]")
		os.Exit(2)
	}
	if err := run(*in, *size, outs); err != nil {
		fmt.Fprintln(os.Stderr, "brandpng:", err)
		os.Exit(1)
	}
}

// run renders in to every file of outs. Both are paths inside the
// directory it runs in - the repository, as make runs it - and nothing
// outside it is read or written.
func run(in string, size int, outs []string) error {
	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	source, err := root.ReadFile(in)
	if err != nil {
		return err
	}
	drawing, err := parse(source)
	if err != nil {
		return fmt.Errorf("%s: %w", in, err)
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, render(drawing, size)); err != nil {
		return err
	}
	for _, out := range outs {
		if err := root.WriteFile(out, encoded.Bytes(), 0o644); err != nil {
			return err
		}
		fmt.Printf("brandpng: %s (%dx%d, %d bytes)\n", out, size, size, encoded.Len())
	}
	return nil
}

// point is a point of the SVG's user space.
type point struct{ x, y float64 }

// shape is one painted element: an area to fill, or a set of polylines
// and circles to stroke, in one colour.
type shape struct {
	colour color.NRGBA
	// fill, when set, is the rounded rectangle filled.
	fill *roundedRect
	// polylines and circles are stroked with width.
	polylines [][]point
	circles   []circle
	width     float64
}

type roundedRect struct{ x, y, w, h, r float64 }

type circle struct {
	c point
	r float64
}

// drawing is the viewBox and the shapes, in painting order.
type drawing struct {
	minX, minY, width, height float64
	shapes                    []shape
}

// element is an SVG element as encoding/xml reads it.
type element struct {
	XMLName  xml.Name
	Attrs    []xml.Attr `xml:",any,attr"`
	Children []element  `xml:",any"`
}

func (e element) attr(name string) string {
	for _, a := range e.Attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// style is what a group hands down to its children.
type style struct {
	fill, stroke string
	width        float64
	cap, join    string
}

func parse(source []byte) (drawing, error) {
	var root element
	if err := xml.Unmarshal(source, &root); err != nil {
		return drawing{}, err
	}
	if root.XMLName.Local != "svg" {
		return drawing{}, errors.New("not an SVG")
	}
	box := numbers(root.attr("viewBox"))
	if len(box) != 4 || box[2] <= 0 || box[3] <= 0 {
		return drawing{}, errors.New("no viewBox of four numbers")
	}
	d := drawing{minX: box[0], minY: box[1], width: box[2], height: box[3]}
	if err := d.walk(root.Children, style{fill: "#000000"}); err != nil {
		return drawing{}, err
	}
	return d, nil
}

func (d *drawing) walk(children []element, inherited style) error {
	for _, e := range children {
		s := inherited
		if v := e.attr("fill"); v != "" {
			s.fill = v
		}
		if v := e.attr("stroke"); v != "" {
			s.stroke = v
		}
		if v := e.attr("stroke-width"); v != "" {
			w, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return fmt.Errorf("stroke-width %q", v)
			}
			s.width = w
		}
		if v := e.attr("stroke-linecap"); v != "" {
			s.cap = v
		}
		if v := e.attr("stroke-linejoin"); v != "" {
			s.join = v
		}
		if e.attr("transform") != "" || e.attr("opacity") != "" || e.attr("style") != "" {
			return fmt.Errorf("<%s>: transform, opacity and style are not rendered", e.XMLName.Local)
		}
		switch e.XMLName.Local {
		case "title", "desc":
		case "g":
			if err := d.walk(e.Children, s); err != nil {
				return err
			}
		case "rect":
			if err := d.rect(e, s); err != nil {
				return err
			}
		case "path", "circle":
			if err := d.stroked(e, s); err != nil {
				return err
			}
		default:
			return fmt.Errorf("<%s> is not rendered", e.XMLName.Local)
		}
	}
	return nil
}

func (d *drawing) rect(e element, s style) error {
	v := func(name string) float64 {
		f, _ := strconv.ParseFloat(e.attr(name), 64)
		return f
	}
	if s.stroke != "" && s.stroke != "none" {
		return errors.New("a stroked rect is not rendered")
	}
	if e.attr("ry") != "" && e.attr("ry") != e.attr("rx") {
		return errors.New("a rect with rx and ry apart is not rendered")
	}
	colour, err := hexColour(s.fill)
	if err != nil {
		return err
	}
	r := roundedRect{x: v("x"), y: v("y"), w: v("width"), h: v("height"), r: v("rx")}
	r.r = math.Min(r.r, math.Min(r.w, r.h)/2)
	d.shapes = append(d.shapes, shape{colour: colour, fill: &r})
	return nil
}

func (d *drawing) stroked(e element, s style) error {
	if s.fill != "none" {
		return fmt.Errorf("<%s>: only strokes are rendered, with fill none", e.XMLName.Local)
	}
	if s.cap != "round" || s.join != "round" || s.width <= 0 {
		return fmt.Errorf("<%s>: only round caps and joins of a width are rendered", e.XMLName.Local)
	}
	colour, err := hexColour(s.stroke)
	if err != nil {
		return err
	}
	sh := shape{colour: colour, width: s.width}
	if e.XMLName.Local == "circle" {
		n := func(name string) float64 {
			f, _ := strconv.ParseFloat(e.attr(name), 64)
			return f
		}
		sh.circles = []circle{{c: point{n("cx"), n("cy")}, r: n("r")}}
	} else {
		if sh.polylines, err = flatten(e.attr("d")); err != nil {
			return err
		}
	}
	d.shapes = append(d.shapes, sh)
	return nil
}

func hexColour(v string) (color.NRGBA, error) {
	if len(v) != 7 || v[0] != '#' {
		return color.NRGBA{}, fmt.Errorf("colour %q is not #rrggbb", v)
	}
	rgb, err := hex.DecodeString(v[1:])
	if err != nil {
		return color.NRGBA{}, fmt.Errorf("colour %q", v)
	}
	return color.NRGBA{R: rgb[0], G: rgb[1], B: rgb[2], A: 0xff}, nil
}

// numbers reads the numbers of an attribute: separated by spaces or
// commas, or by the sign of the next.
func numbers(s string) []float64 {
	var out []float64
	for _, token := range tokens(s) {
		if f, err := strconv.ParseFloat(token, 64); err == nil {
			out = append(out, f)
		}
	}
	return out
}

// tokens splits path data into commands and numbers.
func tokens(s string) []string {
	var out []string
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == ',' || c == '\t' || c == '\n' || c == '\r':
			i++
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			// A command; an exponent is read with its number below.
			out = append(out, string(c))
			i++
		default:
			j := i
			if s[j] == '-' || s[j] == '+' {
				j++
			}
			dot := false
			for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || (s[j] == '.' && !dot)) {
				dot = dot || s[j] == '.'
				j++
			}
			if j < len(s) && (s[j] == 'e' || s[j] == 'E') {
				j++
				if j < len(s) && (s[j] == '-' || s[j] == '+') {
					j++
				}
				for j < len(s) && s[j] >= '0' && s[j] <= '9' {
					j++
				}
			}
			if j == i {
				j++
			}
			out = append(out, s[i:j])
			i = j
		}
	}
	return out
}

// flatten turns path data into polylines: lines as they are, quadratic
// curves and elliptical arcs in short segments.
func flatten(d string) ([][]point, error) {
	toks := tokens(d)
	var lines [][]point
	var line []point
	var cur, start point
	command := ""
	next := func() (float64, error) {
		if len(toks) == 0 {
			return 0, errors.New("path data ends inside a command")
		}
		f, err := strconv.ParseFloat(toks[0], 64)
		if err != nil {
			return 0, fmt.Errorf("path data: %q is no number", toks[0])
		}
		toks = toks[1:]
		return f, nil
	}
	read := func(n int) ([]float64, error) {
		out := make([]float64, n)
		for i := range out {
			f, err := next()
			if err != nil {
				return nil, err
			}
			out[i] = f
		}
		return out, nil
	}
	for len(toks) > 0 {
		if c := toks[0]; len(c) == 1 && strings.Contains("MmLlHhVvQqAaZz", c) {
			command = c
			toks = toks[1:]
		} else if command == "" {
			return nil, fmt.Errorf("path data begins with %q", c)
		}
		relative := command == strings.ToLower(command)
		base := point{}
		if relative {
			base = cur
		}
		switch strings.ToUpper(command) {
		case "M":
			v, err := read(2)
			if err != nil {
				return nil, err
			}
			if len(line) > 1 {
				lines = append(lines, line)
			}
			cur = point{base.x + v[0], base.y + v[1]}
			start, line = cur, []point{cur}
			// Pairs after a moveto are lineto.
			command = map[bool]string{true: "l", false: "L"}[relative]
		case "L":
			v, err := read(2)
			if err != nil {
				return nil, err
			}
			cur = point{base.x + v[0], base.y + v[1]}
			line = append(line, cur)
		case "H":
			v, err := read(1)
			if err != nil {
				return nil, err
			}
			cur = point{base.x + v[0], cur.y}
			line = append(line, cur)
		case "V":
			v, err := read(1)
			if err != nil {
				return nil, err
			}
			cur = point{cur.x, base.y + v[0]}
			line = append(line, cur)
		case "Q":
			v, err := read(4)
			if err != nil {
				return nil, err
			}
			control, end := point{base.x + v[0], base.y + v[1]}, point{base.x + v[2], base.y + v[3]}
			const steps = 48
			for i := 1; i <= steps; i++ {
				t := float64(i) / steps
				u := 1 - t
				line = append(line, point{
					u*u*cur.x + 2*u*t*control.x + t*t*end.x,
					u*u*cur.y + 2*u*t*control.y + t*t*end.y,
				})
			}
			cur = end
		case "A":
			v, err := read(7)
			if err != nil {
				return nil, err
			}
			end := point{base.x + v[5], base.y + v[6]}
			line = append(line, arc(cur, end, v[0], v[1], v[2], v[3] != 0, v[4] != 0)...)
			cur = end
		case "Z":
			line = append(line, start)
			cur = start
			command = ""
		}
	}
	if len(line) > 1 {
		lines = append(lines, line)
	}
	return lines, nil
}

// arc flattens an elliptical arc from p1 to p2 as SVG 1.1 (Appendix F.6.5,
// the conversion from endpoint to centre parameterisation) defines it.
func arc(p1, p2 point, rx, ry, degrees float64, large, sweep bool) []point {
	if rx == 0 || ry == 0 {
		return []point{p2}
	}
	rx, ry = math.Abs(rx), math.Abs(ry)
	phi := degrees * math.Pi / 180
	cos, sin := math.Cos(phi), math.Sin(phi)
	dx, dy := (p1.x-p2.x)/2, (p1.y-p2.y)/2
	x1, y1 := cos*dx+sin*dy, -sin*dx+cos*dy
	if lambda := x1*x1/(rx*rx) + y1*y1/(ry*ry); lambda > 1 {
		rx, ry = rx*math.Sqrt(lambda), ry*math.Sqrt(lambda)
	}
	num := rx*rx*ry*ry - rx*rx*y1*y1 - ry*ry*x1*x1
	den := rx*rx*y1*y1 + ry*ry*x1*x1
	coef := math.Sqrt(math.Max(0, num/den))
	if large == sweep {
		coef = -coef
	}
	cx1, cy1 := coef*rx*y1/ry, -coef*ry*x1/rx
	cx, cy := cos*cx1-sin*cy1+(p1.x+p2.x)/2, sin*cx1+cos*cy1+(p1.y+p2.y)/2
	angle := func(ux, uy, vx, vy float64) float64 {
		return math.Atan2(ux*vy-uy*vx, ux*vx+uy*vy)
	}
	theta := angle(1, 0, (x1-cx1)/rx, (y1-cy1)/ry)
	delta := angle((x1-cx1)/rx, (y1-cy1)/ry, (-x1-cx1)/rx, (-y1-cy1)/ry)
	if !sweep && delta > 0 {
		delta -= 2 * math.Pi
	} else if sweep && delta < 0 {
		delta += 2 * math.Pi
	}
	const steps = 96
	out := make([]point, 0, steps)
	for i := 1; i <= steps; i++ {
		a := theta + delta*float64(i)/steps
		ex, ey := rx*math.Cos(a), ry*math.Sin(a)
		out = append(out, point{cos*ex - sin*ey + cx, sin*ex + cos*ey + cy})
	}
	out[len(out)-1] = p2
	return out
}

// covers reports whether the shape paints the point p.
func (s shape) covers(p point) bool {
	if s.fill != nil {
		return s.fill.contains(p)
	}
	half := s.width / 2
	for _, c := range s.circles {
		if math.Abs(math.Hypot(p.x-c.c.x, p.y-c.c.y)-c.r) <= half {
			return true
		}
	}
	for _, line := range s.polylines {
		for i := 1; i < len(line); i++ {
			if segmentDistance(p, line[i-1], line[i]) <= half {
				return true
			}
		}
	}
	return false
}

func (r roundedRect) contains(p point) bool {
	if p.x < r.x || p.x > r.x+r.w || p.y < r.y || p.y > r.y+r.h {
		return false
	}
	cx := math.Max(r.x+r.r, math.Min(p.x, r.x+r.w-r.r))
	cy := math.Max(r.y+r.r, math.Min(p.y, r.y+r.h-r.r))
	return math.Hypot(p.x-cx, p.y-cy) <= r.r
}

func segmentDistance(p, a, b point) float64 {
	dx, dy := b.x-a.x, b.y-a.y
	t := 0.0
	if l := dx*dx + dy*dy; l > 0 {
		t = math.Max(0, math.Min(1, ((p.x-a.x)*dx+(p.y-a.y)*dy)/l))
	}
	return math.Hypot(p.x-(a.x+t*dx), p.y-(a.y+t*dy))
}

// render paints the drawing on a square of size pixels: each sample takes
// the colour of the last shape that covers it, or none, and each pixel is
// the average of its samples, its colour weighted by their alpha.
func render(d drawing, size int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	sx, sy := d.width/float64(size), d.height/float64(size)
	for py := range size {
		for px := range size {
			var r, g, b, a float64
			for j := range samples {
				for i := range samples {
					p := point{
						d.minX + (float64(px)+(float64(i)+0.5)/samples)*sx,
						d.minY + (float64(py)+(float64(j)+0.5)/samples)*sy,
					}
					for k := len(d.shapes) - 1; k >= 0; k-- {
						if s := d.shapes[k]; s.covers(p) {
							r, g, b, a = r+float64(s.colour.R), g+float64(s.colour.G), b+float64(s.colour.B), a+1
							break
						}
					}
				}
			}
			if a == 0 {
				continue
			}
			img.SetNRGBA(px, py, color.NRGBA{
				R: uint8(math.Round(r / a)), G: uint8(math.Round(g / a)), B: uint8(math.Round(b / a)),
				A: uint8(math.Round(255 * a / (samples * samples))),
			})
		}
	}
	return img
}
