package main

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
)

// Ліміти для захисту від zip-бомб.
const (
	maxDocxSize      = 50 << 20  // макс. розмір одного розпакованого docx
	maxXMLPartSize   = 100 << 20 // макс. розмір одного XML усередині docx
	maxTotalUnpacked = 1 << 30   // сумарно розпаковано з архіву
)

type Relationships struct {
	Items []struct {
		ID     string `xml:"Id,attr"`
		Target string `xml:"Target,attr"`
		Type   string `xml:"Type,attr"`
	} `xml:"Relationship"`
}

type Numbering struct {
	AbstractNums []struct {
		ID   string `xml:"abstractNumId,attr"`
		Lvls []struct {
			Ilvl   string `xml:"ilvl,attr"`
			NumFmt struct {
				Val string `xml:"val,attr"`
			} `xml:"numFmt"`
		} `xml:"lvl"`
	} `xml:"abstractNum"`

	Nums []struct {
		NumID         string `xml:"numId,attr"`
		AbstractNumID struct {
			Val string `xml:"val,attr"`
		} `xml:"abstractNumId"`
	} `xml:"num"`
}

// docxSource — один docx-файл для обробки (з диска або з архіву).
type docxSource struct {
	Name string
	Open func() ([]byte, error)
}

// ProcessDirectory — CLI-режим: всі .docx з папки -> CSV файл.
func ProcessDirectory(inputDir, outputCSV string) error {
	files, err := os.ReadDir(inputDir)
	if err != nil {
		return err
	}

	var sources []docxSource
	for _, f := range files {
		if f.IsDir() || !isDocxName(f.Name()) {
			continue
		}
		full := filepath.Join(inputDir, f.Name())
		sources = append(sources, docxSource{
			Name: f.Name(),
			Open: func() ([]byte, error) { return os.ReadFile(full) },
		})
	}

	csvFile, err := os.Create(outputCSV)
	if err != nil {
		return err
	}
	defer csvFile.Close()

	_, err = WriteCSV(csvFile, sources)
	return err
}

// ProcessZip — веб-режим: всі .docx з zip-архіву -> CSV у w.
// Повертає кількість оброблених файлів і помилки по окремих файлах.
func ProcessZip(r io.ReaderAt, size int64, w io.Writer) (int, []string, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return 0, nil, fmt.Errorf("це не схоже на ZIP-архів: %w", err)
	}

	var total int64
	var sources []docxSource
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := decodeZipName(f)
		if strings.HasPrefix(name, "__MACOSX/") {
			continue
		}
		base := path.Base(strings.ReplaceAll(name, `\`, "/"))
		if !isDocxName(base) {
			continue
		}
		f := f
		sources = append(sources, docxSource{
			Name: base,
			Open: func() ([]byte, error) {
				if f.UncompressedSize64 > maxDocxSize {
					return nil, errors.New("файл завеликий")
				}
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				data, err := readLimited(rc, maxDocxSize)
				if err != nil {
					return nil, err
				}
				total += int64(len(data))
				if total > maxTotalUnpacked {
					return nil, errors.New("перевищено сумарний розмір розпакованих файлів")
				}
				return data, nil
			},
		})
	}

	if len(sources) == 0 {
		return 0, nil, errors.New("в архіві не знайдено жодного .docx файлу")
	}

	return writeCSVWithErrors(w, sources)
}

// WriteCSV пише CSV з заголовком; файли з помилками пропускаються.
func WriteCSV(w io.Writer, sources []docxSource) (int, error) {
	n, _, err := writeCSVWithErrors(w, sources)
	return n, err
}

func writeCSVWithErrors(w io.Writer, sources []docxSource) (int, []string, error) {
	sort.SliceStable(sources, func(i, j int) bool {
		ni, nj := fileNumber(sources[i].Name), fileNumber(sources[j].Name)
		if ni != nj {
			return ni < nj
		}
		return sources[i].Name < sources[j].Name
	})

	writer := csv.NewWriter(w)
	if err := writer.Write([]string{"Filename", "First Link", "HTML Content"}); err != nil {
		return 0, nil, err
	}

	var processed int
	var fileErrors []string
	for _, src := range sources {
		log.Println("Обробляємо:", src.Name)
		data, err := src.Open()
		if err == nil {
			var firstLink, htmlContent string
			firstLink, htmlContent, err = ConvertDocxBytes(data)
			if err == nil {
				err = writer.Write([]string{src.Name, firstLink, htmlContent})
				if err != nil {
					return processed, fileErrors, err
				}
				processed++
				continue
			}
		}
		log.Println("Помилка з файлом", src.Name, ":", err)
		fileErrors = append(fileErrors, src.Name+": "+err.Error())
	}

	writer.Flush()
	return processed, fileErrors, writer.Error()
}

func isDocxName(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".docx") && !strings.HasPrefix(name, "~$")
}

// decodeZipName: архіви, створені старим Windows-архіватором, мають імена в CP866.
func decodeZipName(f *zip.File) string {
	if !f.NonUTF8 || utf8.ValidString(f.Name) {
		return f.Name
	}
	if s, err := charmap.CodePage866.NewDecoder().String(f.Name); err == nil {
		return s
	}
	return f.Name
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("файл завеликий")
	}
	return data, nil
}

func ConvertDocxToHTML(filename string) (string, string, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return "", "", err
	}
	return ConvertDocxBytes(data)
}

func ConvertDocxBytes(data []byte) (string, string, error) {
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", "", fmt.Errorf("не вдалося відкрити docx: %w", err)
	}

	var documentXML, relsXML, numberingXML []byte

	for _, f := range r.File {
		var dst *[]byte
		switch f.Name {
		case "word/document.xml":
			dst = &documentXML
		case "word/_rels/document.xml.rels":
			dst = &relsXML
		case "word/numbering.xml":
			dst = &numberingXML
		default:
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return "", "", err
		}
		*dst, err = readLimited(rc, maxXMLPartSize)
		rc.Close()
		if err != nil {
			return "", "", err
		}
	}

	if len(documentXML) == 0 {
		return "", "", errors.New("у файлі немає word/document.xml")
	}

	// ---- relationships
	relsMap := map[string]string{}
	if len(relsXML) > 0 {
		var rels Relationships
		xml.Unmarshal(relsXML, &rels)
		for _, r := range rels.Items {
			if strings.Contains(r.Type, "hyperlink") {
				relsMap[r.ID] = r.Target
			}
		}
	}

	// ---- numbering (ul / ol)
	listType := map[string]string{}
	if len(numberingXML) > 0 {
		var numbering Numbering
		xml.Unmarshal(numberingXML, &numbering)

		abstractType := map[string]string{}
		for _, abs := range numbering.AbstractNums {
			for _, lvl := range abs.Lvls {
				if lvl.Ilvl == "0" {
					if lvl.NumFmt.Val == "bullet" {
						abstractType[abs.ID] = "ul"
					} else {
						abstractType[abs.ID] = "ol"
					}
				}
			}
		}

		for _, n := range numbering.Nums {
			if t, ok := abstractType[n.AbstractNumID.Val]; ok {
				listType[n.NumID] = t
			}
		}
	}

	// ---- document parse
	paragraphs, firstLink := extractParagraphs(documentXML, relsMap)

	var result strings.Builder
	var inList bool
	var currentListType string
	skipFirstLink := true // Пропускаємо перше посилання

	for _, p := range paragraphs {
		text := strings.TrimSpace(p.Text)
		if text == "" {
			continue
		}

		// Видаляємо перше посилання з HTML (якщо це перший параграф з посиланням)
		if skipFirstLink && p.HasFirstLink {
			skipFirstLink = false
			continue
		}

		// ----- H2
		if p.Style == "Heading2" {
			if inList {
				result.WriteString("</" + currentListType + ">\n")
				inList = false
			}
			result.WriteString("<h2>" + text + "</h2>\n")
			continue
		}

		// ----- LIST
		if p.NumID != "" {
			t := listType[p.NumID]
			if t == "" {
				t = "ul"
			}

			if !inList || currentListType != t {
				if inList {
					result.WriteString("</" + currentListType + ">\n")
				}
				result.WriteString("<" + t + ">\n")
				inList = true
				currentListType = t
			}

			result.WriteString("<li>" + text + "</li>\n")
			continue
		}

		// ----- звичайний абзац
		if inList {
			result.WriteString("</" + currentListType + ">\n")
			inList = false
		}

		result.WriteString("<p>" + text + "</p>\n")
	}

	if inList {
		result.WriteString("</" + currentListType + ">\n")
	}

	return firstLink, result.String(), nil
}

type ParsedParagraph struct {
	Text         string
	Style        string
	NumID        string
	HasFirstLink bool
}

func extractParagraphs(documentXML []byte, relsMap map[string]string) ([]ParsedParagraph, string) {
	decoder := xml.NewDecoder(bytes.NewReader(documentXML))
	var paragraphs []ParsedParagraph
	var firstLink string
	firstLinkFound := false

	for {
		tok, err := decoder.Token()
		if err != nil {
			break
		}

		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "p" {
			p, link := parseParagraph(decoder, se, relsMap, !firstLinkFound)
			paragraphs = append(paragraphs, p)

			if !firstLinkFound && link != "" {
				firstLink = link
				firstLinkFound = true
			}
		}
	}

	return paragraphs, firstLink
}

func parseParagraph(decoder *xml.Decoder, startElem xml.StartElement, relsMap map[string]string, captureFirstLink bool) (ParsedParagraph, string) {
	var result ParsedParagraph
	var textBuilder strings.Builder

	depth := 1
	var style string
	var numID string
	var firstLinkInParagraph string
	isFirstLinkParagraph := false

	for depth > 0 {
		tok, err := decoder.Token()
		if err != nil {
			break
		}

		switch t := tok.(type) {
		case xml.StartElement:
			depth++

			// Стиль параграфа
			if t.Name.Local == "pStyle" {
				for _, attr := range t.Attr {
					if attr.Name.Local == "val" {
						style = attr.Value
					}
				}
			}

			// Номер списку
			if t.Name.Local == "numId" {
				for _, attr := range t.Attr {
					if attr.Name.Local == "val" {
						numID = attr.Value
					}
				}
			}

			// Гіперпосилання
			if t.Name.Local == "hyperlink" {
				var rid string
				for _, attr := range t.Attr {
					if attr.Name.Local == "id" {
						rid = attr.Value
					}
				}

				linkText := extractHyperlinkText(decoder, &depth)
				if url, ok := relsMap[rid]; ok {
					// Зберігаємо перше посилання
					if captureFirstLink && firstLinkInParagraph == "" {
						firstLinkInParagraph = url
						isFirstLinkParagraph = true
						// Не додаємо це посилання в текст
					} else {
						// Додаємо інші посилання в текст
						textBuilder.WriteString(`<a href="`)
						textBuilder.WriteString(html.EscapeString(url))
						textBuilder.WriteString(`">`)
						textBuilder.WriteString(html.EscapeString(linkText))
						textBuilder.WriteString(`</a>`)
					}
				} else {
					textBuilder.WriteString(html.EscapeString(linkText))
				}
			}

			// Звичайний текст
			if t.Name.Local == "t" {
				var text string
				decoder.DecodeElement(&text, &t)
				textBuilder.WriteString(html.EscapeString(text))
				depth--
			}

		case xml.EndElement:
			depth--
		}
	}

	result.Text = textBuilder.String()
	result.Style = style
	result.NumID = numID
	result.HasFirstLink = isFirstLinkParagraph

	return result, firstLinkInParagraph
}

func extractHyperlinkText(decoder *xml.Decoder, depth *int) string {
	var textBuilder strings.Builder

	for *depth > 0 {
		tok, err := decoder.Token()
		if err != nil {
			break
		}

		switch t := tok.(type) {
		case xml.StartElement:
			(*depth)++
			if t.Name.Local == "t" {
				var text string
				decoder.DecodeElement(&text, &t)
				textBuilder.WriteString(text)
				(*depth)--
			}

		case xml.EndElement:
			(*depth)--
			if t.Name.Local == "hyperlink" {
				return textBuilder.String()
			}
		}
	}

	return textBuilder.String()
}

func fileNumber(name string) int {
	// Витягуємо число на початку імені файлу (до першого нецифрового символу)
	i := 0
	for i < len(name) && name[i] >= '0' && name[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0
	}
	n, _ := strconv.Atoi(name[:i])
	return n
}
