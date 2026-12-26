package webui

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/go-xmlfmt/xmlfmt"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/tekig/clerk/internal/entity"
	"github.com/tekig/clerk/internal/logger"
	"github.com/tekig/clerk/internal/pb"
	"github.com/tekig/clerk/internal/searcher"
	"github.com/tekig/clerk/internal/uuid"
	"github.com/tekig/clerk/internal/x/xstring"
	"github.com/tidwall/pretty"
	"google.golang.org/protobuf/encoding/protojson"
)

type WebUI struct {
	searcher *searcher.Searcher
	server   *echo.Echo
	style    *chroma.Style
	formater *html.Formatter
	template *template.Template
	address  string
}

type SearcherConfig struct {
	Searcher *searcher.Searcher
	Address  string
}

const (
	formatHTML  = "html"
	formatPJSON = "pjson"
)

var errBadRequest = errors.New("bad request")

type jsonError struct {
	Error string `json:"error"`
}

//go:embed static/*
var static embed.FS

func NewWebUI(config SearcherConfig) (*WebUI, error) {
	s := styles.Get("xcode-dark")
	if s == nil {
		s = styles.Fallback
	}

	g := &WebUI{
		searcher: config.Searcher,
		server:   echo.New(),
		style:    s,
		template: template.New(""),
		formater: html.New(html.WithClasses(true)),
		address:  config.Address,
	}

	tmplFuncs := map[string]any{
		"print_id":   g.printID,
		"pretty":     g.pretty,
		"pretty_css": g.prettyCSS,
		"title":      g.title,
	}

	g.template.Funcs(tmplFuncs)
	template.Must(g.template.ParseFS(static, "static/*.html"))

	g.server.Use(
		middleware.Recover(),
		logger.EchoLogger(),
	)

	g.server.GET("/", g.Index)
	g.server.GET("/event/:id", g.Search)

	return g, nil
}

func (g *WebUI) Index(c echo.Context) error {
	if err := g.template.ExecuteTemplate(c.Response(), "index", nil); err != nil {
		return fmt.Errorf("template: %w", err)
	}

	return nil
}

func (g *WebUI) Search(c echo.Context) error {
	format := c.QueryParam("format")
	switch format {
	case "", formatHTML, formatPJSON:
	default:
		return g.renderError(c, formatHTML, fmt.Errorf("%w: unknown format `%s`", errBadRequest, format))
	}

	event, err := g.search(c)
	if err != nil {
		return g.renderError(c, format, err)
	}

	if format == formatPJSON {
		data, err := protojson.MarshalOptions{Multiline: true}.Marshal(event)
		if err != nil {
			return g.renderError(c, format, fmt.Errorf("marshal event: %w", err))
		}

		return c.JSONBlob(http.StatusOK, data)
	}

	return g.renderHTML(c, http.StatusOK, "event", event)
}

func (g *WebUI) search(c echo.Context) (*pb.Event, error) {
	id, err := uuid.FromString(c.Param("id"))
	if err != nil {
		return nil, fmt.Errorf("%w: id from string: %w", errBadRequest, err)
	}

	event, err := g.searcher.Search(c.Request().Context(), id)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}

	return event, nil
}

func (g *WebUI) renderError(c echo.Context, format string, err error) error {
	var code int
	var message string
	switch {
	case errors.Is(err, errBadRequest):
		code, message = http.StatusBadRequest, err.Error()
	case errors.Is(err, entity.ErrNotFound):
		code, message = http.StatusNotFound, "event not found"
	default:
		// Details are only for the log
		code, message = http.StatusInternalServerError, "internal server error"
	}

	logger.WithAttrs(c.Request().Context(), slog.String("error", err.Error()))

	if format == formatPJSON {
		return c.JSON(code, jsonError{Error: message})
	}

	return g.renderHTML(c, code, "error", message)
}

func (g *WebUI) renderHTML(c echo.Context, code int, name string, data any) error {
	// Render to buffer, so a template error does not leave a partial response
	buf := bytes.NewBuffer(nil)
	if err := g.template.ExecuteTemplate(buf, name, data); err != nil {
		return fmt.Errorf("template %s: %w", name, err)
	}

	return c.HTMLBlob(code, buf.Bytes())
}

func (g *WebUI) Run() error {
	return g.server.Start(g.address)
}

func (g *WebUI) Shutdown() error {
	return g.server.Shutdown(context.Background())
}

func (g *WebUI) title(e *pb.Event) string {
	if e == nil {
		return "Clerk"
	}

	traceID := entity.MetaValueUnknown
	spanID := entity.MetaValueUnknown
	for _, a := range e.Attributes {
		if a.Key == entity.MetaTraceID {
			if value := a.GetAsString(); value != "" {
				traceID = xstring.LimitRight(value, 6)
			}
		}
		if a.Key == entity.MetaSpanID {
			if value := a.GetAsString(); value != "" {
				spanID = xstring.LimitRight(value, 6)
			}
		}
	}

	return fmt.Sprintf("Clerk-%s-%s", traceID, spanID)
}

func (g *WebUI) printID(id []byte) string {
	if id == nil {
		return ""
	}

	return uuid.UUID(id).String()
}

func (g *WebUI) prettyCSS() template.CSS {
	buf := bytes.NewBuffer(nil)

	if err := g.formater.WriteCSS(buf, g.style); err != nil {
		buf.WriteString(fmt.Errorf("write css: %w", err).Error())
	}

	return template.CSS(buf.String())
}

func (g *WebUI) pretty(v any) template.HTML {
	var raw string
	switch v := v.(type) {
	case *pb.Attribute_AsString:
		raw = v.AsString
	case *pb.Attribute_AsInt64:
		raw = fmt.Sprintf("%d", v.AsInt64)
	case *pb.Attribute_AsDouble:
		raw = fmt.Sprintf("%v", v.AsDouble)
	case *pb.Attribute_AsBool:
		raw = fmt.Sprintf("%v", v.AsBool)
	default:
		raw = fmt.Sprintf("%v", v)
	}

	text, err := g.highlight(raw)
	if err != nil {
		text = fmt.Errorf("highlight: %w", err).Error()
	}

	return template.HTML(text)
}

func (g *WebUI) highlight(text string) (string, error) {
	l := lexers.Fallback
	switch {
	case strings.HasPrefix(text, "{"):
		buf := pretty.Pretty([]byte(text))
		text = string(buf)
		l = lexers.Get("json")
	case strings.HasPrefix(text, "<"):
		text = xmlfmt.FormatXML(text, "\t", " ")
		l = lexers.Get("xml")
	}

	it, err := l.Tokenise(nil, text)
	if err != nil {
		return "", fmt.Errorf("tokinise: %w", err)
	}

	buf := bytes.NewBuffer(nil)
	if err := g.formater.Format(buf, g.style, it); err != nil {
		return "", fmt.Errorf("format: %w", err)
	}

	return buf.String(), nil
}
