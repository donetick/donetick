package assistant

import (
	"encoding/json"
	"sort"
	"time"
)

// What the API returns is written for the app, not for a model: these
// helpers keep what the assistant needs and drop the rest, so a large
// household's chore list still fits comfortably in a request.

type choreView struct {
	ID             int        `json:"id"`
	Name           string     `json:"name"`
	Description    string     `json:"description,omitempty"`
	NextDueDate    *time.Time `json:"nextDueDate"`
	FrequencyType  string     `json:"frequencyType"`
	Frequency      int        `json:"frequency,omitempty"`
	IsRolling      bool       `json:"isRolling,omitempty"`
	AssignedTo     *int       `json:"assignedTo"`
	Assignees      []int      `json:"assignees,omitempty"`
	AssignStrategy string     `json:"assignStrategy,omitempty"`
	Priority       int        `json:"priority,omitempty"`
	Points         *int       `json:"points,omitempty"`
	Labels         []string   `json:"labels,omitempty"`
	LabelIDs       []int      `json:"labelIds,omitempty"`
	ProjectID      *int       `json:"projectId,omitempty"`
	CreatedBy      int        `json:"createdBy,omitempty"`
	IsActive       bool       `json:"isActive"`
}

type choreRecord struct {
	ID            int        `json:"id"`
	Name          string     `json:"name"`
	Description   *string    `json:"description"`
	NextDueDate   *time.Time `json:"nextDueDate"`
	FrequencyType string     `json:"frequencyType"`
	Frequency     int        `json:"frequency"`
	IsRolling     bool       `json:"isRolling"`
	AssignedTo    *int       `json:"assignedTo"`
	Assignees     []struct {
		UserID int `json:"userId"`
	} `json:"assignees"`
	AssignStrategy string `json:"assignStrategy"`
	Priority       int    `json:"priority"`
	Points         *int   `json:"points"`
	LabelsV2       []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"labelsV2"`
	ProjectID *int `json:"projectId"`
	CreatedBy int  `json:"createdBy"`
	IsActive  bool `json:"isActive"`
}

func (r choreRecord) view() choreView {
	v := choreView{
		ID: r.ID, Name: r.Name, NextDueDate: r.NextDueDate, FrequencyType: r.FrequencyType,
		IsRolling: r.IsRolling, AssignedTo: r.AssignedTo, AssignStrategy: r.AssignStrategy,
		Priority: r.Priority, Points: r.Points, ProjectID: r.ProjectID, CreatedBy: r.CreatedBy, IsActive: r.IsActive,
	}
	if r.FrequencyType != "once" {
		v.Frequency = r.Frequency
	}
	if r.Description != nil {
		v.Description = truncate(*r.Description, 200)
	}
	for _, a := range r.Assignees {
		v.Assignees = append(v.Assignees, a.UserID)
	}
	for _, l := range r.LabelsV2 {
		v.Labels = append(v.Labels, l.Name)
		v.LabelIDs = append(v.LabelIDs, l.ID)
	}
	return v
}

// slimChores rewrites a list_chores response; anything it cannot read is
// passed on unchanged.
func slimChores(body []byte) string {
	var records []choreRecord
	if err := json.Unmarshal(body, &records); err != nil {
		return string(body)
	}
	views := make([]choreView, 0, len(records))
	for _, r := range records {
		views = append(views, r.view())
	}
	sort.SliceStable(views, func(i, j int) bool {
		a, b := views[i].NextDueDate, views[j].NextDueDate
		switch {
		case a == nil:
			return false
		case b == nil:
			return true
		}
		return a.Before(*b)
	})
	out, _ := json.Marshal(views)
	return string(out)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

type memberRecord struct {
	UserID      int    `json:"userId"`
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
	Role        string `json:"role"`
	IsActive    bool   `json:"isActive"`
}

type memberView struct {
	UserID int    `json:"userId"`
	Name   string `json:"name"`
	Role   string `json:"role"`
}

func members(body []byte) ([]memberView, error) {
	var records []memberRecord
	if err := json.Unmarshal(body, &records); err != nil {
		return nil, err
	}
	out := make([]memberView, 0, len(records))
	for _, m := range records {
		if !m.IsActive {
			continue
		}
		name := m.DisplayName
		if name == "" {
			name = m.Username
		}
		out = append(out, memberView{UserID: m.UserID, Name: name, Role: m.Role})
	}
	return out, nil
}

type historyRecord struct {
	ChoreID     int        `json:"choreId"`
	CompletedBy int        `json:"completedBy"`
	PerformedAt *time.Time `json:"performedAt"`
	Status      int        `json:"status"`
	Points      *int       `json:"points"`
}

type memberLoad struct {
	UserID            int    `json:"userId"`
	Name              string `json:"name"`
	ActiveAssigned    int    `json:"activeChoresAssigned"`
	Overdue           int    `json:"overdue"`
	DueNext7Days      int    `json:"dueNext7Days"`
	CompletedLast30   int    `json:"completedLast30Days"`
	PointsLast30      int    `json:"pointsLast30Days"`
	SharePctCompleted int    `json:"shareOfCompletionsPct"`
}

type workload struct {
	Members    []memberLoad `json:"members"`
	Unassigned int          `json:"activeChoresUnassigned"`
	Note       string       `json:"note"`
}

// computeWorkload summarizes who carries which part of the circle's chores.
func computeWorkload(people []memberView, chores []choreRecord, history []historyRecord, now time.Time) workload {
	byID := map[int]*memberLoad{}
	out := workload{Note: "Completions count completed (not skipped) chores; overdue and due counts are active chores by their current assignee."}
	for _, p := range people {
		out.Members = append(out.Members, memberLoad{UserID: p.UserID, Name: p.Name})
	}
	for i := range out.Members {
		byID[out.Members[i].UserID] = &out.Members[i]
	}
	week := now.Add(7 * 24 * time.Hour)
	for _, c := range chores {
		if !c.IsActive {
			continue
		}
		if c.AssignedTo == nil {
			out.Unassigned++
			continue
		}
		m := byID[*c.AssignedTo]
		if m == nil {
			continue
		}
		m.ActiveAssigned++
		if c.NextDueDate != nil {
			if c.NextDueDate.Before(now) {
				m.Overdue++
			} else if c.NextDueDate.Before(week) {
				m.DueNext7Days++
			}
		}
	}
	cutoff := now.Add(-30 * 24 * time.Hour)
	total := 0
	for _, h := range history {
		// 1 is a completion; skips and pending approvals don't count.
		if h.Status != 1 || h.PerformedAt == nil || h.PerformedAt.Before(cutoff) {
			continue
		}
		m := byID[h.CompletedBy]
		if m == nil {
			continue
		}
		m.CompletedLast30++
		total++
		if h.Points != nil {
			m.PointsLast30 += *h.Points
		}
	}
	if total > 0 {
		for i := range out.Members {
			out.Members[i].SharePctCompleted = out.Members[i].CompletedLast30 * 100 / total
		}
	}
	return out
}
