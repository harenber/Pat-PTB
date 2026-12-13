// Package ptb provides transport for Pat using the PACTOR-TCP-Bridge (PTB)
// PTB connects to SCS PACTOR modems via WA8DED Hostmode over TCP
package ptb

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/la5nta/wl2k-go/transport"
)

const (
	DefaultAddr     = "localhost:8300"
	DefaultDataAddr = "localhost:8301"

	// closeTimeout bounds how long Close waits for an active link to disconnect.
	closeTimeout = 5 * time.Second
)

// ErrModemClosed is returned when the PTB command connection has been lost
// or the modem has been closed.
var ErrModemClosed = errors.New("ptb: modem closed")

// Modem represents a PTB (PACTOR-TCP-Bridge) connection
type Modem struct {
	addr     string
	dataAddr string
	mycall   string

	cmdConn  net.Conn
	dataConn net.Conn

	cmdReader *bufio.Reader
	mu        sync.Mutex

	listeners  map[uint64]func(Event)
	listenerID uint64
	eventsMu   sync.RWMutex

	// done is closed when the command connection is lost or the modem is closed.
	done      chan struct{}
	doneOnce  sync.Once
	err       error // reason for done, set before done is closed
	closeOnce sync.Once

	state      ModemState
	remotecall string

	debug      bool
	activeConn *Conn

	// Deadline management
	deadlineMu     sync.Mutex
	deadlineCancel chan struct{}
}

// ModemState represents the current state of the modem
type ModemState int

const (
	StateDisconnected ModemState = iota
	StateConnecting
	StateConnected
	StateBusy
)

// Event represents events from the modem
type Event struct {
	Type EventType
	Data string
}

type EventType int

const (
	EventConnected EventType = iota
	EventDisconnected
	EventBusy
	EventData
	EventError
)

// OpenTCP opens a connection to PTB
func OpenTCP(addr, dataAddr, mycall string) (*Modem, error) {
	if addr == "" {
		addr = DefaultAddr
	}
	if dataAddr == "" {
		// If data address not specified, use command port + 1
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid address format: %w", err)
		}
		var cmdPort int
		_, err = fmt.Sscanf(port, "%d", &cmdPort)
		if err != nil {
			return nil, fmt.Errorf("invalid port format: %w", err)
		}
		dataAddr = fmt.Sprintf("%s:%d", host, cmdPort+1)
	}

	m := &Modem{
		addr:           addr,
		dataAddr:       dataAddr,
		mycall:         mycall,
		listeners:      make(map[uint64]func(Event)),
		done:           make(chan struct{}),
		state:          StateDisconnected,
		debug:          true,
		deadlineCancel: make(chan struct{}),
	}

	// Connect to command socket
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to PTB command socket: %w", err)
	}
	m.cmdConn = conn
	m.cmdReader = bufio.NewReader(conn)

	// Connect to data socket
	dataConn, err := net.DialTimeout("tcp", dataAddr, 10*time.Second)
	if err != nil {
		e := conn.Close()
		if e != nil {
			log.Printf("ptb: error closing data connection: %v", e)
		}
		return nil, fmt.Errorf("failed to connect to PTB data socket: %w", err)
	}
	m.dataConn = dataConn

	// Initialize modem
	if err := m.initialize(); err != nil {
		e := m.Close()
		if e != nil {
			log.Printf("ptb: error closing modem: %s", e)
		}
		return nil, fmt.Errorf("failed to initialize PTB: %w", err)
	}

	// Start event handler
	go m.handleEvents()

	return m, nil
}

// initialize sends initial commands to PTB
func (m *Modem) initialize() error {

	// Set callsign
	if err := m.sendCommand(fmt.Sprintf("I %s", m.mycall)); err != nil {
		return err
	}

	return nil
}

// markDone records why the modem stopped working and closes m.done (once).
func (m *Modem) markDone(err error) {
	m.doneOnce.Do(func() {
		m.err = err
		close(m.done)
	})
}

// closedErr returns the reason the modem is unusable, or nil if it is alive.
func (m *Modem) closedErr() error {
	select {
	case <-m.done:
		return m.err
	default:
		return nil
	}
}

// sendCommand sends a command to the command socket
func (m *Modem) sendCommand(cmd string) error {
	if err := m.closedErr(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.debug {
		log.Printf("PTB TX CMD: %s", cmd)
	}

	_, err := fmt.Fprintf(m.cmdConn, "%s\r", cmd)
	if err != nil {
		log.Printf("ptb: failed to send command to PTB command socket: %s", err)
		return err
	}
	return nil
}

// handleEvents processes incoming events from PTB
func (m *Modem) handleEvents() {
	for {
		line, err := m.cmdReader.ReadString('\r')
		if err != nil {
			if m.debug {
				log.Printf("PTB RX error: %v", err)
			}
			m.markDone(fmt.Errorf("%w: %v", ErrModemClosed, err))
			m.notifyListeners(Event{Type: EventError, Data: err.Error()})
			return
		}

		line = strings.TrimSpace(line)
		if m.debug {
			log.Printf("PTB RX CMD: %s", line)
		}

		m.processResponse(line)
	}
}

// processResponse interprets WA8DED hostmode responses
func (m *Modem) processResponse(resp string) {
	if len(resp) == 0 {
		return
	}

	switch {
	case strings.Contains(resp, "CONNECTED to"):
		m.state = StateConnected
		parts := strings.Fields(resp)
		if len(parts) >= 4 {
			m.remotecall = parts[3]
		}
		m.notifyListeners(Event{Type: EventConnected, Data: m.remotecall})

	case strings.Contains(resp, "DISCONNECTED fm"):
		m.state = StateDisconnected
		m.remotecall = ""
		m.notifyListeners(Event{Type: EventDisconnected})

	case strings.Contains(resp, "CHANNEL NOT CONNECTED"):
		m.state = StateDisconnected
		m.remotecall = ""
		m.notifyListeners(Event{Type: EventDisconnected})

	case strings.Contains(resp, "BUSY"):
		m.state = StateBusy
		m.notifyListeners(Event{Type: EventBusy})

	case strings.Contains(resp, "LINK FAILURE"):
		m.state = StateDisconnected
		m.remotecall = ""
		m.notifyListeners(Event{Type: EventError, Data: "Link failure"})

	default:
		// Other responses
		if m.debug {
			log.Printf("PTB: Unhandled response: %s", resp)
		}
	}
}

// Dial establishes a connection to a remote station
func (m *Modem) Dial(targetcall string) (*Conn, error) {
	m.mu.Lock()
	if m.state != StateDisconnected {
		m.mu.Unlock()
		return nil, errors.New("modem not in disconnected state")
	}
	m.state = StateConnecting
	m.mu.Unlock()

	// Send connect command
	cmd := fmt.Sprintf("C %s", targetcall)
	if err := m.sendCommand(cmd); err != nil {
		m.state = StateDisconnected
		return nil, err
	}

	// Wait for connection or timeout
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	connected := make(chan bool, 1)
	listener := func(e Event) {
		if e.Type == EventConnected {
			connected <- true
		} else if e.Type == EventError || e.Type == EventDisconnected {
			connected <- false
		}
	}

	defer m.AddListener(listener)()

	select {
	case success := <-connected:
		if !success {
			return nil, errors.New("connection failed")
		}
	case <-ctx.Done():
		err := m.sendCommand("DD")
		if err != nil {
			log.Printf("ptb: error sending DD command: %s", err)
		}
		m.state = StateDisconnected
		return nil, errors.New("connection timeout")
	}

	conn := &Conn{
		modem:      m,
		remotecall: targetcall,
		localcall:  m.mycall,
	}
	m.mu.Lock()
	m.activeConn = conn
	m.mu.Unlock()

	// Setup listener to handle remote disconnects
	conn.setupDisconnectListener()

	return conn, nil
}

// Listen puts the modem in listen mode
func (m *Modem) Listen() error {
	return m.sendCommand("%L 1")
}

// Busy returns whether the channel is busy
func (m *Modem) Busy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state == StateBusy
}

func (m *Modem) Disconnect() {
	if m.debug {
		log.Printf("PTB Disconnect requested.")
	}
	if m.closedErr() != nil {
		return // nothing to disconnect, the command connection is gone
	}
	// we have to ensure that all data is in the modem before calling "D" to avoid a race condition
	time.Sleep(4 * time.Second)
	//m.sendCommand("%C")         //clear the buffer to avoid modem lockup
	err := m.sendCommand("D")
	if err != nil {
		log.Printf("ptb: error sending D command: %s", err)
	}
	for m.state != StateDisconnected && m.closedErr() == nil {
		time.Sleep(100 * time.Millisecond)
	}
}

// AddListener registers an event listener. The returned function removes it
// again; it is safe to call more than once.
func (m *Modem) AddListener(fn func(Event)) (remove func()) {
	m.eventsMu.Lock()
	defer m.eventsMu.Unlock()
	if m.listeners == nil {
		m.listeners = make(map[uint64]func(Event))
	}
	m.listenerID++
	id := m.listenerID
	m.listeners[id] = fn
	return func() {
		m.eventsMu.Lock()
		defer m.eventsMu.Unlock()
		delete(m.listeners, id)
	}
}

// notifyListeners sends an event to all registered listeners
func (m *Modem) notifyListeners(e Event) {
	m.eventsMu.RLock()
	defer m.eventsMu.RUnlock()
	for _, listener := range m.listeners {
		go listener(e)
	}
}

// SetDebug enables/disables debug output
func (m *Modem) SetDebug(debug bool) {
	m.debug = debug
}

// Close closes the PTB connection. It is safe to call more than once.
func (m *Modem) Close() error {
	var err error
	m.closeOnce.Do(func() { err = m.close() })
	return err
}

func (m *Modem) close() error {
	var errs []error

	if m.cmdConn != nil {
		// Send disconnect if connected, and wait (bounded) for the link to drop
		if m.state != StateDisconnected && m.closedErr() == nil {
			err := m.sendCommand("DD")
			if err != nil {
				log.Printf("ptb: error sending DD command: %s", err)
			}
			deadline := time.Now().Add(closeTimeout)
			for m.state != StateDisconnected && m.closedErr() == nil && time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
			}
		}

		if err := m.cmdConn.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	if m.dataConn != nil {
		if err := m.dataConn.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	m.markDone(ErrModemClosed)

	if len(errs) > 0 {
		return fmt.Errorf("errors closing PTB: %v", errs)
	}

	return nil
}

// Ping verifies the connection is still alive
func (m *Modem) Ping() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.cmdConn == nil {
		return errors.New("not connected")
	}
	if err := m.closedErr(); err != nil {
		return err
	}

	// Set a short write deadline for the ping (not a read deadline, which
	// would interfere with the event loop reading the same socket)
	err := m.cmdConn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if err != nil {
		log.Printf("ptb: error setting deadline: %s", err)
	}
	defer func() {
		err := m.cmdConn.SetWriteDeadline(time.Time{})
		if err != nil {
			log.Printf("ptb: error setting deadline: %s", err)
		}
	}()

	// Send status request
	_, err = fmt.Fprintf(m.cmdConn, "@B\r")
	return err
}

// interruptRead temporarily sets a deadline to interrupt blocked reads, then resets it
func (m *Modem) interruptRead() {
	m.deadlineMu.Lock()
	defer m.deadlineMu.Unlock()

	// Cancel any pending deadline reset
	select {
	case m.deadlineCancel <- struct{}{}:
	default:
	}

	// Set deadline to interrupt current read
	err := m.dataConn.SetReadDeadline(time.Now())
	if err != nil {
		log.Printf("ptb: error setting read deadline: %s", err)
	}

	// Schedule deadline reset
	go func() {
		select {
		case <-time.After(10 * time.Millisecond):
			m.deadlineMu.Lock()
			err := m.dataConn.SetReadDeadline(time.Time{})
			if err != nil {
				log.Printf("ptb: error setting read deadline: %s", err)
			}
			m.deadlineMu.Unlock()
		case <-m.deadlineCancel:
			// Cancelled, don't reset deadline
			return
		}
	}()
}

// clearReadDeadline ensures the read deadline is cleared for new connections
func (m *Modem) clearReadDeadline() {
	m.deadlineMu.Lock()
	defer m.deadlineMu.Unlock()

	// Cancel any pending deadline reset
	select {
	case m.deadlineCancel <- struct{}{}:
	default:
	}

	// Clear the deadline
	err := m.dataConn.SetReadDeadline(time.Time{})
	if err != nil {
		log.Printf("ptb: error setting read deadline: %s", err)
	}
}

// Implement transport.Dialer interface
var _ transport.Dialer = (*Modem)(nil)

func (m *Modem) DialURL(url *transport.URL) (net.Conn, error) {
	return m.Dial(url.Target)
}
