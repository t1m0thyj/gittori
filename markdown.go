package main

import (
	"bytes"
	"html"
	"html/template"
	"log"
	"regexp"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer"
	goldmarkhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/util"
)

var markdown = goldmark.New(
	goldmark.WithExtensions(extension.Strikethrough, extension.Linkify, extension.TaskList,
		// The page doesn't allow style attributes
		extension.NewTable(extension.WithTableCellAlignMethod(extension.TableCellAlignAttribute))),
	goldmark.WithRendererOptions(goldmarkhtml.WithHardWraps(), renderer.WithNodeRenderers(util.Prioritized(plainNodes{}, 100))))

var (
	htmlTag    = regexp.MustCompile(`(?s)<!--.*?(-->|$)|<[^>]*>`)
	htmlImage  = regexp.MustCompile(`<img\s[^>]*\bsrc="(https?://[^"]*)"`)
	lineBreaks = regexp.MustCompile(`\s*\n\s*`)
)

// renderMarkdown shows text from GitHub, which anyone can have written, so
// HTML in it is never passed on. Only the text between the tags is kept.
func renderMarkdown(text string) template.HTML {
	var out bytes.Buffer
	if err := markdown.Convert([]byte(text), &out); err != nil {
		log.Printf("render markdown: %v", err)
		return template.HTML("<pre>" + html.EscapeString(text) + "</pre>")
	}
	return template.HTML(out.String())
}

func withoutTags(raw string) string {
	text := html.EscapeString(html.UnescapeString(htmlTag.ReplaceAllString(raw, "")))
	for _, image := range htmlImage.FindAllStringSubmatch(raw, -1) {
		text += `<a href="` + html.EscapeString(html.UnescapeString(image[1])) + `">Image</a>`
	}
	return strings.TrimSpace(text)
}

// plainNodes replaces how goldmark renders HTML and images. Images become
// links: they aren't in the backup, and loading them would tell others what is
// read here.
type plainNodes struct{}

func (plainNodes) RegisterFuncs(r renderer.NodeRendererFuncRegisterer) {
	r.Register(ast.KindHTMLBlock, func(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
		block := node.(*ast.HTMLBlock)
		raw := string(block.Lines().Value(source))
		if block.HasClosure() {
			raw += string(block.ClosureLine.Value(source))
		}
		if text := withoutTags(raw); entering && text != "" {
			w.WriteString("<p>" + lineBreaks.ReplaceAllString(text, "<br>\n") + "</p>\n")
		}
		return ast.WalkContinue, nil
	})
	r.Register(ast.KindRawHTML, func(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
		if raw := string(node.(*ast.RawHTML).Segments.Value(source)); entering && strings.HasPrefix(raw, "<br") {
			w.WriteString("<br>")
		} else if entering {
			w.WriteString(withoutTags(raw))
		}
		return ast.WalkContinue, nil
	})
	r.Register(ast.KindImage, func(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
		link := string(node.(*ast.Image).Destination)
		linked := node.Parent().Kind() != ast.KindLink && strings.HasPrefix(link, "http")
		if entering && linked {
			w.WriteString(`<a href="` + html.EscapeString(link) + `">`)
		}
		if entering && !node.HasChildren() {
			w.WriteString("Image")
		}
		if !entering && linked {
			w.WriteString("</a>")
		}
		return ast.WalkContinue, nil
	})
}
