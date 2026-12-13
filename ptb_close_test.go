package ptb

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// fakePTB is the server side of a fake PTB command/data socket pair.
type fakePTB struct {
	cmd  net.Conn
	data net.Conn
}

// openFake starts a fake PTB on two local TCP ports and opens a Modem to it.
func openFake(t *testing.T) (*Modem, *fakePTB) {
	t.Helper()
	cmdLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dataLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmdLn.Close(); dataLn.Close() })

	f := &fakePTB{}
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		var err error
		if f.cmd, err = cmdLn.Accept(); err != nil {
			return
		}
		go io.Copy(io.Discard, f.cmd) // drain commands sent by the modem
		f.data, _ = dataLn.Accept()
	}()

	m, err := OpenTCP(cmdLn.Addr().String(), dataLn.Addr().String(), "TEST")
	if err != nil {
		t.Fatal(err)
	}
	<-accepted
	t.Cleanup(func() {
		m.Close()
		if f.cmd != nil {
			f.cmd.Close()
		}
		if f.data != nil {
			f.data.Close()
		}
	})
	return m, f
}

// within fails the test if fn does not return within d.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %v", what, d)
	}
}

func TestPingAfterConnectionLoss(t *testing.T) {
	m, f := openFake(t)
	if err := m.Ping(); err != nil {
		t.Fatalf("Ping on live modem: %v", err)
	}

	f.cmd.Close() // PTB goes away
	select {
	case <-m.done:
	case <-time.After(time.Second):
		t.Fatal("read loop did not notice connection loss")
	}

	if err := m.Ping(); !errors.Is(err, ErrModemClosed) {
		t.Fatalf("Ping after connection loss = %v, want ErrModemClosed", err)
	}
}

func TestAcceptReturnsOnConnectionLoss(t *testing.T) {
	m, f := openFake(t)
	ln, err := m.NewListener()
	if err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := ln.Accept()
		errCh <- err
	}()
	time.Sleep(50 * time.Millisecond) // let Accept block

	f.cmd.Close()
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrModemClosed) {
			t.Fatalf("Accept = %v, want ErrModemClosed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Accept did not return after connection loss")
	}
}

func TestCloseAfterConnectionLoss(t *testing.T) {
	m, f := openFake(t)
	f.cmd.Close()
	<-m.done
	within(t, time.Second, "Close", func() { m.Close() })
	within(t, time.Second, "second Close", func() { m.Close() })
}

func TestCloseWhileConnectedOrBusy(t *testing.T) {
	for _, resp := range []string{"*** CONNECTED to N0CALL", "*** BUSY fm N0CALL"} {
		m, f := openFake(t)
		f.cmd.Write([]byte(resp + "\r"))
		time.Sleep(50 * time.Millisecond)
		// PTB answers DD with a disconnect
		go func() {
			time.Sleep(100 * time.Millisecond)
			f.cmd.Write([]byte("*** DISCONNECTED fm N0CALL\r"))
		}()
		within(t, time.Second, "Close", func() { m.Close() })
		if err := m.Ping(); !errors.Is(err, ErrModemClosed) {
			t.Errorf("Ping after Close = %v, want ErrModemClosed", err)
		}
	}
}

func TestCloseWhileConnectedPTBUnresponsive(t *testing.T) {
	m, f := openFake(t)
	f.cmd.Write([]byte("*** CONNECTED to N0CALL\r"))
	time.Sleep(50 * time.Millisecond)
	// PTB never answers DD; Close must still return (bounded by closeTimeout)
	within(t, closeTimeout+time.Second, "Close", func() { m.Close() })
}

func TestNewListenerOnDeadModem(t *testing.T) {
	m, f := openFake(t)
	f.cmd.Close()
	<-m.done

	if _, err := m.NewListener(); !errors.Is(err, ErrModemClosed) {
		t.Fatalf("NewListener on dead modem = %v, want ErrModemClosed", err)
	}
	if n := len(m.listeners); n != 0 {
		t.Fatalf("failed NewListener left %d listener(s) registered", n)
	}
}

func TestListenerCloseUnregisters(t *testing.T) {
	m, _ := openFake(t)
	ln, err := m.NewListener()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(m.listeners); n != 1 {
		t.Fatalf("expected 1 listener, got %d", n)
	}
	ln.Close()
	ln.Close() // idempotent
	if n := len(m.listeners); n != 0 {
		t.Fatalf("Listener.Close left %d listener(s) registered", n)
	}
}

func TestRemoveListener(t *testing.T) {
	m := &Modem{}
	remove1 := m.AddListener(func(Event) {})
	m.AddListener(func(Event) {})
	remove1()
	remove1() // idempotent
	if n := len(m.listeners); n != 1 {
		t.Fatalf("expected 1 listener after removal, got %d", n)
	}
}
