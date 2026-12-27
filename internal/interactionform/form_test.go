package interactionform

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInteractionFormRejectsInvalidQuestions(t *testing.T) {
	for _, test := range []struct {
		name      string
		questions []Question
		want      string
	}{
		{
			name:      "missing prompt",
			questions: []Question{{Options: []Option{{Label: "Postgres"}}}},
			want:      "requires a prompt",
		},
		{
			name:      "missing options",
			questions: []Question{{Prompt: "Database?"}},
			want:      "requires at least one option",
		},
		{
			name:      "missing option label",
			questions: []Question{{Prompt: "Database?", Options: []Option{{}}}},
			want:      "requires a label",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := New("Questions", nil, test.questions)
			require.Error(t, err, "New() error")
			require.Contains(t, err.Error(), test.want, "New() error")
		})
	}
}

func TestNormalizeResolutionUsesQuestionOrder(t *testing.T) {
	value := resolutionTestForm(t)
	resolution, err := NormalizeResolution(value, Resolution{Answers: []Answer{
		{OptionIndices: []int{0}},
		{OptionIndices: []int{0}},
	}})
	require.NoError(t, err, "NormalizeResolution() error")
	require.Len(t, resolution.Answers, 2, "answers")

	for _, test := range []struct {
		name     string
		response Resolution
	}{
		{name: "missing answer", response: Resolution{Answers: []Answer{{OptionIndices: []int{0}}}}},
		{
			name:     "unknown option",
			response: Resolution{Answers: []Answer{{OptionIndices: []int{1}}, {OptionIndices: []int{0}}}},
		},
		{
			name:     "negative option",
			response: Resolution{Answers: []Answer{{OptionIndices: []int{-1}}, {OptionIndices: []int{0}}}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := NormalizeResolution(value, test.response)
			require.Error(t, err, "NormalizeResolution() error = nil")
		})
	}
}

func TestNormalizeResolutionAllowsTextOnlyForSelectedOption(t *testing.T) {
	value, err := New("Questions", nil, []Question{{
		Prompt:  "Database?",
		Options: []Option{{Label: "Postgres"}, {Label: "Other", AllowsText: true}},
	}})
	require.NoError(t, err, "New() error")
	_, err = NormalizeResolution(value, Resolution{Answers: []Answer{{
		OptionIndices: []int{0},
		Text:          "SQLite",
	}}})
	require.Error(t, err, "NormalizeResolution() accepted text for a closed option")
	resolution, err := NormalizeResolution(value, Resolution{Answers: []Answer{{
		OptionIndices: []int{1},
		Text:          " SQLite ",
	}}})
	require.NoError(t, err, "NormalizeResolution() error")
	require.Equal(t, "SQLite", resolution.Answers[0].Text, "normalized text")
	_, err = NormalizeResolution(value, Resolution{Answers: []Answer{{OptionIndices: []int{1}}}})
	require.NoError(t, err, "NormalizeResolution() rejected omitted optional text")
}

func TestNormalizeResolutionValidatesAndOrdersMultipleSelections(t *testing.T) {
	value, err := New("Questions", nil, []Question{{
		Prompt:   "Services?",
		Multiple: true,
		Options:  []Option{{Label: "API"}, {Label: "Worker"}, {Label: "Other", AllowsText: true}},
	}})
	require.NoError(t, err, "New() error")
	resolution, err := NormalizeResolution(value, Resolution{Answers: []Answer{{
		OptionIndices: []int{2, 0},
		Text:          "Scheduler",
	}}})
	require.NoError(t, err, "NormalizeResolution() error")
	if got := resolution.Answers[0].OptionIndices; len(got) != 2 || got[0] != 0 || got[1] != 2 {
		t.Fatalf("normalized option indices = %v", got)
	}
	_, err = NormalizeResolution(value, Resolution{Answers: []Answer{{OptionIndices: []int{0, 0}}}})
	require.Error(t, err, "NormalizeResolution() accepted a duplicate selection")

	single := resolutionTestForm(t)
	_, err = NormalizeResolution(single, Resolution{Answers: []Answer{
		{OptionIndices: []int{0, 0}},
		{OptionIndices: []int{0}},
	}})
	require.Error(t, err, "NormalizeResolution() accepted multiple selections for a single-select question")
}

func resolutionTestForm(t *testing.T) Form {
	t.Helper()
	value, err := New("Questions", nil, []Question{
		{Prompt: "Database?", Options: []Option{{Label: "Postgres"}}},
		{Prompt: "Region?", Options: []Option{{Label: "US"}}},
	})
	require.NoError(t, err, "New() error")
	return value
}

func TestQuestionToolResultKeepsPositionalIdentityForDuplicateLabels(t *testing.T) {
	result := RenderAnswers(
		Form{Questions: []Question{{
			Prompt:   "Choose",
			Multiple: true,
			Options:  []Option{{Label: "Other"}, {Label: "Other", AllowsText: true}},
		}}},
		Resolution{Answers: []Answer{{OptionIndices: []int{0, 1}}}},
	)
	require.Len(t, result.Answers, 1, "question result = %+v", result)
	require.Equal(t, 0, result.Answers[0].QuestionIndex, "question result = %+v", result)
	selected := result.Answers[0].SelectedOptions
	require.Len(t, selected, 2, "selected options")
	require.Equal(t, 0, selected[0].OptionIndex, "selected options")
	require.Equal(t, 1, selected[1].OptionIndex, "selected options")
	require.Equal(t, "Other", selected[0].Label, "selected options")
	require.Equal(t, "Other", selected[1].Label, "selected options")
}
