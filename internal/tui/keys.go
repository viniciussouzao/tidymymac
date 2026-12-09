package tui

import "github.com/charmbracelet/bubbles/key"

type keyMap struct {
	Up                key.Binding
	Down              key.Binding
	Select            key.Binding
	Confirm           key.Binding
	Back              key.Binding
	Quit              key.Binding
	SelectAll         key.Binding
	ReRun             key.Binding
	GenerateScript    key.Binding
	FullPath          key.Binding
	NextList          key.Binding
	ToggleShowAll     key.Binding
	ShowErrors        key.Binding
	Filter            key.Binding
	ToggleAllSelected key.Binding
	SaveFixScript     key.Binding
}

var keys = keyMap{
	Up:             key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("up/k", "up")),
	Down:           key.NewBinding(key.WithKeys("down", "j"), key.WithHelp("down/j", "'down")),
	Select:         key.NewBinding(key.WithKeys(" ", "x"), key.WithHelp("space", "select/deselect")),
	Confirm:        key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "confirm")),
	Back:           key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
	Quit:           key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q/ctrl+c", "quit")),
	SelectAll:      key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "select all")),
	ReRun:          key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "re-run")),
	GenerateScript: key.NewBinding(key.WithKeys("g"), key.WithHelp("g", "generate script")),
	FullPath:       key.NewBinding(key.WithKeys("f"), key.WithHelp("f", "full path")),
	NextList:       key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "next list")),
	ToggleShowAll:  key.NewBinding(key.WithKeys("v"), key.WithHelp("v", "show all")),
	ShowErrors:     key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "show errors")),
	Filter:         key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "filter")),
	// "A" (shift+a), not "a": lowercase is already SelectAll/ToggleShowAll
	// above. Mirrors the master "select all" checkbox convention -- one key
	// that flips between fully selected and fully deselected, rather than
	// two separate bindings to remember.
	ToggleAllSelected: key.NewBinding(key.WithKeys("A"), key.WithHelp("A", "select/deselect all")),
	// Summary screen only, and only shown when SummaryModel.PendingCommands()
	// is non-empty -- see App.updateSummary.
	SaveFixScript: key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "save fix script")),
}
