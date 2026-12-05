package texttask

import (
	"context"
	"unicode"
)

// Processors may be called concurrently and must cooperate with cancellation.
type Processor interface {
	Analyze(ctx context.Context, text string) (Result, error)
}

type TextAnalyzer struct{}

// Process is the original standalone, synchronous analyzer.
func (a TextAnalyzer) Process(text string) Result {
	result, _ := a.Analyze(context.Background(), text)
	return result
}

func (TextAnalyzer) Analyze(ctx context.Context, text string) (Result, error) {
	var result Result
	if text != "" {
		result.LineCount = 1
	}
	inWord := false
	for _, r := range text {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		result.CharacterCount++
		if r == '\n' {
			result.LineCount++
		}
		if unicode.IsSpace(r) {
			inWord = false
		} else if !inWord {
			result.WordCount++
			inWord = true
		}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return result, nil
}
