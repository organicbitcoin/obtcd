package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/btcsuite/btcd/btcjson"
)

const (
	rpcRequestID    = 1
	showHelpMessage = "Specify -h to show available options"
	listCmdMessage  = "Specify -l to list available commands"
)

// commandUsage displays the usage for a specific command.
func commandUsage(w io.Writer, method string) {
	usage, err := btcjson.MethodUsageText(method)
	if err != nil {
		// This should never happen since the method was already checked
		// before calling this function, but be safe.
		fmt.Fprintln(w, "Failed to obtain command usage:", err)
		return
	}

	fmt.Fprintln(w, "Usage:")
	fmt.Fprintf(w, "  %s\n", usage)
}

// usage displays the general usage when the help flag is not displayed and
// an invalid command was specified.  The commandUsage function is used
// instead when a valid command was specified.
func usage(w io.Writer, errorMessage string) {
	appName := filepath.Base(os.Args[0])
	appName = strings.TrimSuffix(appName, filepath.Ext(appName))
	fmt.Fprintln(w, errorMessage)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintf(w, "  %s [OPTIONS] <command> <args...>\n\n",
		appName)
	fmt.Fprintln(w, showHelpMessage)
	fmt.Fprintln(w, listCmdMessage)
}

var errCommandComplete = errors.New("informational command completed")
var errCommandOutput = errors.New("failed to write command output")

func commandResult(err error) error {
	if err != nil {
		return fmt.Errorf("%w: %w", errCommandOutput, err)
	}
	return errCommandComplete
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, in io.Reader, out, stderr io.Writer) int {
	cfg, args, err := loadConfig(args, out, stderr)
	if errors.Is(err, errCommandComplete) {
		return 0
	}
	if errors.Is(err, errCommandOutput) {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err != nil {
		fmt.Fprintln(stderr, "Failed to load config:", err)
		return 1
	}
	return runCommand(cfg, args, in, out, stderr)
}

// runCommand returns a process exit code. Keep diagnostics off stdout so a
// script can consume the result directly.
func runCommand(cfg *config, args []string, in io.Reader, out, stderr io.Writer) int {
	if len(args) < 1 {
		usage(stderr, "No command specified")
		return 1
	}

	// Ensure the specified method identifies a valid registered command and
	// is one of the usable types.
	method := args[0]
	usageFlags, err := btcjson.MethodUsageFlags(method)
	if err != nil {
		fmt.Fprintf(stderr, "Unrecognized command '%s'\n", method)
		fmt.Fprintln(stderr, listCmdMessage)
		return 1
	}
	if usageFlags&unusableFlags != 0 {
		fmt.Fprintf(stderr, "The '%s' command can only be used via "+
			"websockets\n", method)
		fmt.Fprintln(stderr, listCmdMessage)
		return 1
	}

	// Convert remaining command line args to a slice of interface values
	// to be passed along as parameters to new command creation function.
	//
	// Since some commands, such as submitblock, can involve data which is
	// too large for the Operating System to allow as a normal command line
	// parameter, support using '-' as an argument to allow the argument
	// to be read from a stdin pipe.
	bio := bufio.NewReader(in)
	params := make([]interface{}, 0, len(args[1:]))
	for _, arg := range args[1:] {
		if arg == "-" {
			param, err := bio.ReadString('\n')
			if err != nil && err != io.EOF {
				fmt.Fprintf(stderr, "Failed to read data "+
					"from stdin: %v\n", err)
				return 1
			}
			if err == io.EOF && len(param) == 0 {
				fmt.Fprintln(stderr, "Not enough lines "+
					"provided on stdin")
				return 1
			}
			param = strings.TrimRight(param, "\r\n")
			params = append(params, param)
			continue
		}

		params = append(params, arg)
	}

	// Attempt to create the appropriate command using the arguments
	// provided by the user.
	cmd, err := btcjson.NewCmd(method, params...)
	if err != nil {
		if jerr, ok := err.(btcjson.Error); ok {
			fmt.Fprintf(stderr, "%s command: %v (code: %s)\n",
				method, err, jerr.ErrorCode)
		} else {
			fmt.Fprintf(stderr, "%s command: %v\n", method, err)
		}
		commandUsage(stderr, method)
		return 1
	}

	// Marshal the command into a JSON-RPC byte slice in preparation for
	// sending it to the RPC server.
	marshalledJSON, err := btcjson.MarshalCmd(btcjson.RpcVersion1, rpcRequestID, cmd)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	// Send the JSON-RPC request to the server using the user-specified
	// connection configuration.
	result, err := sendPostRequest(marshalledJSON, cfg)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	// Choose how to display the result based on its type.
	strResult := string(result)
	if strings.HasPrefix(strResult, "{") || strings.HasPrefix(strResult, "[") {
		var dst bytes.Buffer
		if err := json.Indent(&dst, result, "", "  "); err != nil {
			fmt.Fprintf(stderr, "Failed to format result: %v\n",
				err)
			return 1
		}
		strResult = dst.String()
	} else if strings.HasPrefix(strResult, `"`) {
		var str string
		if err := json.Unmarshal(result, &str); err != nil {
			fmt.Fprintf(stderr, "Failed to unmarshal result: %v\n",
				err)
			return 1
		}
		strResult = str
	} else if strResult == "null" {
		return 0
	}

	if _, err := fmt.Fprintln(out, strResult); err != nil {
		fmt.Fprintln(stderr, "Failed to write result:", err)
		return 1
	}
	return 0
}
