package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"unicode/utf8"

	"sis3/internal/texttask"
)

type api struct {
	service *texttask.Service
}

type taskResponse struct {
	ID     int              `json:"id"`
	Status texttask.State   `json:"status"`
	Result *texttask.Result `json:"result,omitempty"`
	Error  string           `json:"error,omitempty"`
}

func routes(service *texttask.Service) http.Handler {
	a := api{service: service}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tasks", a.createTask)
	mux.HandleFunc("GET /tasks/{id}", a.getTask)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func (a api) createTask(w http.ResponseWriter, r *http.Request) {
	const maxBody = 1 << 20
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "JSON body exceeds 1 MiB")
		} else {
			writeError(w, http.StatusBadRequest, "could not read request body")
		}
		return
	}
	var input struct {
		Text string `json:"text"`
	}
	if !utf8.Valid(body) || json.Unmarshal(body, &input) != nil {
		writeError(w, http.StatusBadRequest, "expected one UTF-8 JSON object with a string field named text")
		return
	}

	task, err := a.service.CreateAndSubmit(r.Context(), input.Text)
	if err != nil {
		switch {
		case errors.Is(err, texttask.ErrInvalidText):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, texttask.ErrQueueFull), errors.Is(err, texttask.ErrStopped):
			writeError(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusRequestTimeout, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "could not submit task")
		}
		return
	}
	w.Header().Set("Location", "/tasks/"+strconv.Itoa(task.ID))
	writeJSON(w, http.StatusAccepted, taskResponse{ID: task.ID, Status: task.State})
}

func (a api) getTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "id must be a positive integer")
		return
	}
	task, err := a.service.Get(id)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	response := taskResponse{ID: task.ID, Status: task.State, Error: task.Error}
	if task.State == texttask.Completed {
		response.Result = &task.Result
	}
	writeJSON(w, http.StatusOK, response)
}
