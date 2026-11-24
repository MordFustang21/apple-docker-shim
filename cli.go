package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/template"
)

type cliClient struct {
	http *http.Client
}

type daemonError struct {
	status  int
	message string
}

func (err daemonError) Error() string { return err.message }

func (c cliClient) request(method, path string, input any) (io.ReadCloser, error) {
	response, err := c.requestResponse(method, path, input)
	if err != nil {
		return nil, err
	}
	return response.Body, nil
}

func (c cliClient) requestResponse(method, path string, input any) (*http.Response, error) {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}

	req, err := http.NewRequest(method, "http://shim"+path, body)
	if err != nil {
		return nil, err
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	response, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}

	if response.StatusCode >= 400 {
		defer response.Body.Close()
		failure := struct{ Message string }{Message: response.Status}
		_ = json.NewDecoder(response.Body).Decode(&failure)
		return nil, daemonError{response.StatusCode, failure.Message}
	}
	return response, nil
}

func (c cliClient) pull(image string) error {
	body, err := c.request("POST", "/images/create?"+url.Values{"fromImage": {image}}.Encode(), nil)
	if err != nil {
		return err
	}
	defer body.Close()

	info, err := os.Stderr.Stat()
	terminal := err == nil && info.Mode()&os.ModeCharDevice != 0 && os.Getenv("TERM") != "dumb"
	return displayPullProgress(body, os.Stderr, terminal)
}

func displayPullProgress(body io.Reader, output io.Writer, terminal bool) error {
	active := false
	defer func() {
		if active {
			fmt.Fprintln(output)
		}
	}()

	decoder := json.NewDecoder(body)
	for {
		var progress struct {
			Status, Error string
			Update        bool
		}
		err := decoder.Decode(&progress)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if progress.Error != "" {
			return errors.New(progress.Error)
		}
		if progress.Status != "" {
			if terminal && (progress.Update || active) {
				fmt.Fprint(output, "\r\x1b[2K")
			}
			if terminal && progress.Update {
				fmt.Fprint(output, progress.Status)
				active = true
			} else {
				fmt.Fprintln(output, progress.Status)
				active = false
			}
		}
	}
}

func (c cliClient) runContainer(args []string) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	var input createRequest
	var name, entrypoint string
	var detach bool
	flags.BoolVar(&detach, "d", false, "Run in the background")
	flags.BoolVar(&detach, "detach", false, "Run in the background")
	flags.BoolVar(&input.HostConfig.AutoRemove, "rm", false, "Remove the container when it stops")
	flags.StringVar(&name, "name", "", "Container name")
	flags.StringVar(&entrypoint, "entrypoint", "", "Override the image entrypoint")
	flags.StringVar(&input.HostConfig.NetworkMode, "network", "", "Container network")
	flags.StringVar(&input.WorkingDir, "workdir", "", "Working directory")
	flags.StringVar(&input.User, "user", "", "Container user")

	env := func(value string) error {
		if !strings.Contains(value, "=") {
			if val, ok := os.LookupEnv(value); ok {
				value += "=" + val
			}
		}
		input.Env = append(input.Env, value)
		return nil
	}

	bind := func(value string) error {
		input.HostConfig.Binds = append(input.HostConfig.Binds, value)
		return nil
	}

	publish := func(value string) error {
		index := strings.LastIndexByte(value, ':')
		host, port := "", value
		if index >= 0 {
			host, port = value[:index], value[index+1:]
		}
		ip, hostPort := "", host
		if index := strings.LastIndexByte(host, ':'); index >= 0 {
			ip, hostPort = strings.Trim(host[:index], "[]"), host[index+1:]
		}
		number, proto, err := parsePort(port)
		if err != nil {
			return err
		}
		key := strconv.Itoa(number) + "/" + proto
		if input.HostConfig.PortBindings == nil {
			input.HostConfig.PortBindings = map[string][]portBinding{}
		}
		input.HostConfig.PortBindings[key] = append(input.HostConfig.PortBindings[key], portBinding{ip, hostPort})
		return nil
	}

	flags.BoolVar(&input.HostConfig.PublishAllPorts, "P", false, "Publish all exposed ports")
	flags.BoolVar(&input.HostConfig.PublishAllPorts, "publish-all", false, "Publish all exposed ports")
	flags.Func("tmpfs", "Mount a tmpfs at path[:options]", func(value string) error {
		target, options, _ := strings.Cut(value, ":")
		if input.HostConfig.Tmpfs == nil {
			input.HostConfig.Tmpfs = map[string]string{}
		}
		input.HostConfig.Tmpfs[target] = options
		return nil
	})

	flags.Func("e", "Environment variable", env)
	flags.Func("env", "Environment variable", env)
	flags.Func("v", "Volume or bind mount", bind)
	flags.Func("volume", "Volume or bind mount", bind)
	flags.Func("p", "Publish a port", publish)
	flags.Func("publish", "Publish a port", publish)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		return errors.New("usage: apple-docker-shim run [OPTIONS] IMAGE [COMMAND [ARG...]]")
	}

	removeAfterExit := !detach && input.HostConfig.AutoRemove
	if removeAfterExit {
		input.HostConfig.AutoRemove = false
	}

	input.Image, input.Cmd = flags.Arg(0), flags.Args()[1:]
	if entrypoint != "" {
		input.Entrypoint = []string{entrypoint}
	}
	create := "/containers/create?" + url.Values{"name": {name}}.Encode()
	body, err := c.request("POST", create, input)
	var failure daemonError
	if errors.As(err, &failure) && failure.status == http.StatusNotFound {
		if err := c.pull(input.Image); err != nil {
			return err
		}
		body, err = c.request("POST", create, input)
	}
	if err != nil {
		return err
	}

	var created struct{ Id string }
	err = json.NewDecoder(body).Decode(&created)
	body.Close()
	if err != nil {
		return err
	}
	route := "/containers/" + url.PathEscape(created.Id)
	body, err = c.request("POST", route+"/start", nil)
	if err != nil {
		cleanup, cleanupErr := c.request("DELETE", route+"?force=true", nil)
		if cleanupErr == nil {
			cleanup.Close()
		}
		return errors.Join(err, cleanupErr)
	}
	body.Close()
	if !detach {
		err := c.runForeground(route)
		if removeAfterExit {
			cleanup, cleanupErr := c.request("DELETE", route, nil)
			if cleanupErr != nil {
				return errors.Join(err, cleanupErr)
			}
			cleanup.Close()
		}
		return err
	}
	fmt.Println(created.Id)
	return nil
}

type containerExit int

func (code containerExit) Error() string {
	return fmt.Sprintf("container exited with status %d", code)
}

func (c cliClient) runForeground(route string) error {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-signals:
			body, err := c.request("POST", route+"/stop", nil)
			if err == nil {
				body.Close()
			}
		case <-done:
		}
	}()

	body, err := c.request("GET", route+"/logs?stdout=true&stderr=true&follow=true&shim-wait=true", nil)
	if err != nil {
		return err
	}
	err = readFrames(body)
	body.Close()
	if err != nil {
		return err
	}

	body, err = c.request("POST", route+"/wait", nil)
	if err != nil {
		return err
	}
	defer body.Close()
	var result struct{ StatusCode int }
	if err := json.NewDecoder(body).Decode(&result); err != nil {
		return err
	}
	if result.StatusCode != 0 {
		return containerExit(result.StatusCode)
	}
	return nil
}

func runClient(socket string, args []string) error {
	client, err := socketClient(socket)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	c := cliClient{client}

	err = c.run(args[0], args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

func (c cliClient) run(command string, args []string) error {
	if command == "run" {
		return c.runContainer(args)
	}

	if command == "exec" {
		return c.execContainer(args)
	}

	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	var format string
	var all, follow, force bool
	var tail string
	var timeout int
	switch command {
	case "ps":
		flags.BoolVar(&all, "a", false, "Include stopped containers")
		flags.BoolVar(&all, "all", false, "Include stopped containers")
	case "logs":
		flags.BoolVar(&follow, "f", false, "Follow logs")
		flags.BoolVar(&follow, "follow", false, "Follow logs")
		flags.StringVar(&tail, "tail", "all", "Number of lines")
	case "rm":
		flags.BoolVar(&force, "f", false, "Remove running containers")
		flags.BoolVar(&force, "force", false, "Remove running containers")
	case "stop":
		flags.IntVar(&timeout, "t", 5, "Seconds to wait")
		flags.IntVar(&timeout, "time", 5, "Seconds to wait")
	case "inspect":
		flags.StringVar(&format, "f", "", "Format the output with a Go template")
		flags.StringVar(&format, "format", "", "Format the output with a Go template")
	case "pull":
	default:
		return fmt.Errorf("unknown command %q", command)
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if command == "ps" {
		if flags.NArg() != 0 {
			return errors.New("ps does not accept arguments")
		}
		return c.list(all)
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("%s requires one container or image name", command)
	}
	id := flags.Arg(0)
	if command == "pull" {
		return c.pull(id)
	}

	route := "/containers/" + url.PathEscape(id)
	method := http.MethodGet
	switch command {
	case "inspect":
		route += "/json"
	case "stop":
		method = http.MethodPost
		route += "/stop?t=" + strconv.Itoa(timeout)
	case "rm":
		method = http.MethodDelete
		route += "?force=" + strconv.FormatBool(force)
	case "logs":
		route += "/logs?" + url.Values{
			"stdout": {"true"}, "stderr": {"true"}, "follow": {strconv.FormatBool(follow)}, "tail": {tail},
		}.Encode()
	}
	response, err := c.requestResponse(method, route, nil)
	if err != nil {
		return err
	}
	body := response.Body
	defer body.Close()
	if command == "inspect" {
		var item json.RawMessage
		if err := json.NewDecoder(body).Decode(&item); err != nil {
			return err
		}
		if format != "" {
			tmpl, err := template.New("inspect").Parse(format)
			if err != nil {
				return err
			}
			var value any
			if err := json.Unmarshal(item, &value); err != nil {
				return err
			}
			var output bytes.Buffer
			if err := tmpl.Execute(&output, value); err != nil {
				return err
			}
			_, err = fmt.Fprintln(os.Stdout, output.String())
			return err
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode([]json.RawMessage{item})
	}
	if command == "logs" {
		tty := response.Header.Get(logTTYHeader)
		if tty == "" {
			// Older daemons do not report the stream format with the logs.
			info, err := c.request("GET", "/containers/"+url.PathEscape(id)+"/json", nil)
			if err != nil {
				return err
			}
			var item struct{ Config struct{ Tty bool } }
			err = json.NewDecoder(info).Decode(&item)
			info.Close()
			if err != nil {
				return err
			}
			tty = strconv.FormatBool(item.Config.Tty)
		}
		if tty == "true" {
			_, err := io.Copy(os.Stdout, body)
			return err
		}
		return readFrames(body)
	}
	fmt.Println(id)
	return nil
}

func (c cliClient) list(all bool) error {
	body, err := c.request("GET", "/containers/json?all="+strconv.FormatBool(all), nil)
	if err != nil {
		return err
	}
	defer body.Close()
	var items []struct{ Id, Image, Status string }
	if err := json.NewDecoder(body).Decode(&items); err != nil {
		return err
	}
	fmt.Println("CONTAINER ID\tIMAGE\tSTATUS")
	for _, item := range items {
		fmt.Printf("%s\t%s\t%s\n", item.Id, item.Image, item.Status)
	}
	return nil
}

func readFrames(body io.Reader) error {
	for {
		var header [8]byte
		if _, err := io.ReadFull(body, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		out := os.Stdout
		if header[0] == 2 {
			out = os.Stderr
		}
		if _, err := io.CopyN(out, body, int64(binary.BigEndian.Uint32(header[4:]))); err != nil {
			return err
		}
	}
}

func (c cliClient) execContainer(args []string) error {
	flags := flag.NewFlagSet("exec", flag.ContinueOnError)
	input := struct {
		Cmd, Env                   []string
		User, WorkingDir           string
		AttachStdout, AttachStderr bool
	}{AttachStdout: true, AttachStderr: true}
	flags.StringVar(&input.User, "u", "", "Container user")
	flags.StringVar(&input.User, "user", "", "Container user")
	flags.StringVar(&input.WorkingDir, "w", "", "Working directory")
	flags.StringVar(&input.WorkingDir, "workdir", "", "Working directory")
	addEnv := func(value string) error {
		if key, _, assigned := strings.Cut(value, "="); !assigned {
			if inherited, ok := os.LookupEnv(key); ok {
				value = key + "=" + inherited
			}
		}
		input.Env = append(input.Env, value)
		return nil
	}
	flags.Func("e", "Environment variable", addEnv)
	flags.Func("env", "Environment variable", addEnv)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() < 2 {
		return errors.New("usage: apple-docker-shim exec [OPTIONS] CONTAINER COMMAND [ARG...]")
	}

	input.Cmd = flags.Args()[1:]
	body, err := c.request("POST", "/containers/"+url.PathEscape(flags.Arg(0))+"/exec", input)
	if err != nil {
		return err
	}
	var session struct{ ID string }
	err = json.NewDecoder(body).Decode(&session)
	body.Close()
	if err != nil {
		return err
	}

	route := "/exec/" + url.PathEscape(session.ID)
	body, err = c.request("POST", route+"/start", struct{}{})
	if err != nil {
		return err
	}
	err = readFrames(body)
	body.Close()
	if err != nil {
		return err
	}

	body, err = c.request("GET", route+"/json", nil)
	if err != nil {
		return err
	}
	defer body.Close()
	var status struct{ ExitCode int }
	if err := json.NewDecoder(body).Decode(&status); err != nil {
		return err
	}
	if status.ExitCode != 0 {
		return containerExit(status.ExitCode)
	}
	return nil
}
