package texttask

type State string

const (
	Pending    State = "pending"
	Queued     State = "queued"
	Processing State = "processing"
	Completed  State = "completed"
	Failed     State = "failed"
)

type Result struct {
	WordCount      int `json:"words"`
	CharacterCount int `json:"characters"`
	LineCount      int `json:"lines"`
}

type Task struct {
	ID     int
	Text   string
	State  State
	Result Result
	Error  string
}
