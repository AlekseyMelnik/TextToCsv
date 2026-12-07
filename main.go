package main

import (
	"os"
)

// Режими запуску:
//
//	docx_text_to_html          — CLI: docx_files/*.docx -> output.csv
//	docx_text_to_html serve    — веб-сервер (порт з $PORT, за замовчуванням 8080)
func main() {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		runServer()
		return
	}

	inputDir := "docx_files"
	outputCSV := "output.csv"

	if err := ProcessDirectory(inputDir, outputCSV); err != nil {
		panic(err)
	}

	println("Готово! Результат збережено в", outputCSV)
}
