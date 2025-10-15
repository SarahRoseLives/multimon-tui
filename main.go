package main

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/bubbles/list"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv" // NEW: Import termenv
)

const listWidth = 25

// --- STYLES ---
var (
	appStyle = lipgloss.NewStyle().Margin(1, 2)
	titleStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#FFFDF5")).
			Background(lipgloss.Color("#25A065")).
			Padding(0, 1).
			Bold(true)
	listStyle = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder(), false, true, false, false).
			BorderForeground(lipgloss.Color("#874BFD")).
			PaddingRight(1)
	viewportStyle = lipgloss.NewStyle().
			PaddingLeft(1)
	statusStyle = lipgloss.NewStyle().
			Foreground(lipgloss.AdaptiveColor{Light: "#A49FA5", Dark: "#777777"}).
			MarginTop(1)
	errorStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("#FF5B5B"))

	// Color styles for different protocols
	protocolColors = map[string]lipgloss.Style{
		"POCSAG": lipgloss.NewStyle().Foreground(lipgloss.Color("#00ADD8")), // Cyan
		"FLEX":   lipgloss.NewStyle().Foreground(lipgloss.Color("#00D892")), // Green
		"AFSK":   lipgloss.NewStyle().Foreground(lipgloss.Color("#D8D800")), // Yellow
		"DTMF":   lipgloss.NewStyle().Foreground(lipgloss.Color("#D85000")), // Orange
		"ZVEI":   lipgloss.NewStyle().Foreground(lipgloss.Color("#A885E5")), // Purple
	}
	defaultOutputStyle = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#333333", Dark: "#DDDDDD"})
)

// --- DECODER LIST ---
var decoders = []list.Item{
	item("AFSK1200"),
	item("AFSK2400"),
	item("AFSK2400_2"),
	item("AFSK2400_3"),
	item("CLIPFSK"),
	item("CCIR"),
	item("DUMPCSV"),
	item("DTMF"),
	item("DZVEI"),
	item("EAS"),
	item("EEA"),
	item("EIA"),
	item("FLEX"),
	item("FLEX_NEXT"),
	item("FMSFSK"),
	item("FSK9600"),
	item("HAPN4800"),
	item("MORSE_CW"),
	item("POCSAG1200"),
	item("POCSAG2400"),
	item("POCSAG512"),
	item("PZVEI"),
	item("UFSK1200"),
	item("X10"),
	item("ZVEI1"),
	item("ZVEI2"),
	item("ZVEI3"),
}

// item implements the list.Item interface
type item string

func (i item) FilterValue() string { return string(i) }
func (i item) Title() string       { return string(i) }
func (i item) Description() string { return "" }

// --- BUBBLETEA MSGS ---
type outputMsg string
type processStartedMsg struct {
	cmd    *exec.Cmd
	stdout io.Reader
}
type processStoppedMsg struct{}
type errorMsg struct {
	err error
}

func (e errorMsg) Error() string { return e.err.Error() }

// --- MODEL ---
type model struct {
	decoderList    list.Model
	outputViewport viewport.Model
	activeDecoder  string
	cmd            *exec.Cmd
	cmdMutex       sync.Mutex
	outputReader   io.Reader
	outputLines    []string
	width          int
	height         int
	ready          bool
	err            error
}

func initialModel() model {
	l := list.New(decoders, list.NewDefaultDelegate(), listWidth, 10)
	l.Title = "Decoders"
	l.SetShowStatusBar(false)
	l.SetFilteringEnabled(false)
	l.Styles.Title = titleStyle

	// Pre-select a default decoder
	for i, dec := range decoders {
		if dec.FilterValue() == "AFSK1200" {
			l.Select(i)
			break
		}
	}

	return model{
		decoderList:   l,
		activeDecoder: "AFSK1200",
	}
}

func (m model) Init() tea.Cmd {
	return startCommand(m.activeDecoder)
}

// --- UPDATE ---
func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var (
		cmd  tea.Cmd
		cmds []tea.Cmd
	)

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		verticalMarginHeight := appStyle.GetVerticalFrameSize() + 2 // Header and footer lines

		if !m.ready {
			m.outputViewport = viewport.New(m.width-listWidth-appStyle.GetHorizontalFrameSize(), m.height-verticalMarginHeight)
			m.outputViewport.Style = viewportStyle
			m.ready = true
		} else {
			m.outputViewport.Width = m.width - listWidth - appStyle.GetHorizontalFrameSize()
			m.outputViewport.Height = m.height - verticalMarginHeight
		}
		m.decoderList.SetHeight(m.height - verticalMarginHeight)

	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			m.cmdMutex.Lock()
			if m.cmd != nil {
				// Stop the command before quitting
				stopCmd := stopCommand(m.cmd)
				m.cmdMutex.Unlock()
				return m, tea.Batch(stopCmd, tea.Quit)
			}
			m.cmdMutex.Unlock()
			return m, tea.Quit

		case "enter":
			selectedItem, ok := m.decoderList.SelectedItem().(item)
			if !ok {
				return m, nil
			}
			newDecoder := string(selectedItem)
			if newDecoder == m.activeDecoder {
				return m, nil // No change
			}

			// Stop the old command and start a new one
			m.activeDecoder = newDecoder
			m.err = nil // Clear previous errors on restart
			m.outputLines = []string{fmt.Sprintf("--- Switching decoder to %s ---", newDecoder)}
			m.outputViewport.SetContent(strings.Join(m.outputLines, "\n"))
			m.outputViewport.GotoBottom()

			m.cmdMutex.Lock()
			stopCmd := stopCommand(m.cmd)
			m.cmd = nil // Immediately nullify to prevent race conditions
			m.cmdMutex.Unlock()

			startCmd := startCommand(m.activeDecoder)
			return m, tea.Batch(stopCmd, startCmd)
		}

	// --- Custom Message Handlers ---
	case processStartedMsg:
		m.cmdMutex.Lock()
		m.cmd = msg.cmd
		m.cmdMutex.Unlock()
		m.outputReader = msg.stdout
		// Start the I/O reading loop
		return m, waitForOutputCmd(m.outputReader)

	case processStoppedMsg:
		m.cmdMutex.Lock()
		m.cmd = nil
		m.cmdMutex.Unlock()
		m.outputReader = nil
		m.outputLines = append(m.outputLines, "--- Process stopped ---")
		m.outputViewport.SetContent(strings.Join(m.outputLines, "\n"))
		m.outputViewport.GotoBottom()
		return m, nil

	case outputMsg:
		// Colorize the output line before appending
		line := string(msg)
		colorizedLine := m.colorizeLine(line)
		m.outputLines = append(m.outputLines, colorizedLine)

		const maxLines = 1000 // Prevent excessive memory usage
		if len(m.outputLines) > maxLines {
			m.outputLines = m.outputLines[len(m.outputLines)-maxLines:]
		}

		m.outputViewport.SetContent(strings.Join(m.outputLines, "\n"))
		m.outputViewport.GotoBottom()

		// Continue the I/O reading loop
		if m.outputReader != nil {
			return m, waitForOutputCmd(m.outputReader)
		}
		return m, nil

	case errorMsg:
		m.err = msg
		m.outputLines = append(m.outputLines, errorStyle.Render("ERROR: "+msg.Error()))
		m.outputViewport.SetContent(strings.Join(m.outputLines, "\n"))
		m.outputViewport.GotoBottom()
		return m, nil // Stop on error
	}

	// Propagate updates to child components
	m.decoderList, cmd = m.decoderList.Update(msg)
	cmds = append(cmds, cmd)

	m.outputViewport, cmd = m.outputViewport.Update(msg)
	cmds = append(cmds, cmd)

	return m, tea.Batch(cmds...)
}

// Helper method to colorize output based on protocol
func (m model) colorizeLine(line string) string {
	// Trim timestamp if present to check the protocol
	trimmedLine := line
	if parts := strings.SplitN(line, "] ", 2); len(parts) == 2 {
		trimmedLine = parts[1]
	}

	for protocol, style := range protocolColors {
		if strings.HasPrefix(trimmedLine, protocol) {
			return style.Render(line)
		}
	}
	return defaultOutputStyle.Render(line)
}

// --- VIEW ---
func (m model) View() string {
	if !m.ready {
		return "Initializing..."
	}

	header := titleStyle.Render("multimon-ng TUI")
	footer := m.footerView()

	list := listStyle.Render(m.decoderList.View())
	viewport := m.outputViewport.View()

	mainContent := lipgloss.JoinHorizontal(lipgloss.Top, list, viewport)

	return appStyle.Render(lipgloss.JoinVertical(lipgloss.Left,
		header,
		mainContent,
		footer,
	))
}

func (m model) footerView() string {
	help := "↑/↓: navigate • enter: select • q: quit"
	status := "Decoder: " + m.activeDecoder

	errorStr := ""
	if m.err != nil {
		errorStr = " | Last Error: " + errorStyle.Render(m.err.Error())
	}

	statusLine := status + errorStr

	width := lipgloss.Width(help) + lipgloss.Width(statusLine)
	space := ""
	if m.width > width {
		space = strings.Repeat(" ", m.width-width-appStyle.GetHorizontalFrameSize())
	}

	return statusStyle.Render(lipgloss.JoinHorizontal(lipgloss.Bottom, help, space, statusLine))
}

// --- COMMANDS ---

// startCommand creates and starts the nc | multimon-ng pipeline.
func startCommand(decoder string) tea.Cmd {
	return func() tea.Msg {
		commandString := fmt.Sprintf("stdbuf -o0 nc 127.0.0.1 7355 | stdbuf -o0 multimon-ng --timestamp -t raw -a %s -", decoder)
		cmd := exec.Command("sh", "-c", commandString)

		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return errorMsg{err}
		}
		cmd.Stderr = cmd.Stdout

		if err := cmd.Start(); err != nil {
			return errorMsg{err}
		}
		return processStartedMsg{cmd: cmd, stdout: stdout}
	}
}

// stopCommand terminates the running command's process group.
func stopCommand(cmd *exec.Cmd) tea.Cmd {
	return func() tea.Msg {
		if cmd == nil || cmd.Process == nil {
			return processStoppedMsg{}
		}

		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if err := cmd.Process.Kill(); err != nil {
				return errorMsg{fmt.Errorf("failed to kill process group and process: %w", err)}
			}
		}

		done := make(chan error, 1)
		go func() {
			done <- cmd.Wait()
		}()
		select {
		case <-time.After(2 * time.Second):
		case <-done:
		}

		return processStoppedMsg{}
	}
}

// waitForOutputCmd is a blocking command that reads the next line of output.
func waitForOutputCmd(r io.Reader) tea.Cmd {
	return func() tea.Msg {
		scanner := bufio.NewScanner(r)
		if scanner.Scan() {
			return outputMsg(scanner.Text())
		}
		if err := scanner.Err(); err != nil {
			return errorMsg{err}
		}
		return processStoppedMsg{}
	}
}

// --- MAIN ---
func main() {
	// NEW: Force a color profile to ensure colors are rendered.
	lipgloss.SetColorProfile(termenv.TrueColor)

	// Check for required command-line tools
	for _, tool := range []string{"nc", "multimon-ng", "stdbuf"} {
		if _, err := exec.LookPath(tool); err != nil {
			msg := fmt.Sprintf("Error: Required command '%s' not found in your PATH.", tool)
			if tool == "stdbuf" {
				msg = fmt.Sprintf("Warning: '%s' not found. Output may be buffered.", tool)
			}
			fmt.Fprintln(os.Stderr, msg)
			if tool != "stdbuf" {
				os.Exit(1)
			}
		}
	}

	// Setup logging for debugging
	if os.Getenv("DEBUG") != "" {
		f, err := tea.LogToFile("debug.log", "debug")
		if err != nil {
			fmt.Println("fatal:", err)
			os.Exit(1)
		}
		defer f.Close()
	}

	p := tea.NewProgram(initialModel(), tea.WithAltScreen(), tea.WithMouseCellMotion())
	if _, err := p.Run(); err != nil {
		log.Fatal("Error running program:", err)
	}
}