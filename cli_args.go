package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
)

const cliUsage = "usage: nanocode [-h] [--version] [--diagnose] [--prompt TEXT] [--json]"

type cliArguments struct {
	Version  bool
	Diagnose bool
	Prompt   *string
	JSON     bool
	Help     bool
}

// parseCLIArguments 保持 Python argparse 的小型命令行契约，避免引入第三方 flag 包。
func parseCLIArguments(argv []string) (cliArguments, error) {
	var arguments cliArguments
	unknown := make([]string, 0)
	for index := 0; index < len(argv); index++ {
		argument := argv[index]
		if argument == "--" {
			unknown = append(unknown, argv[index:]...)
			break
		}
		name, explicitValue, hasExplicitValue := strings.Cut(argument, "=")
		resolved, resolveErr := resolveLongArgument(name)
		if resolveErr != nil {
			return cliArguments{}, resolveErr
		}
		if resolved != "" {
			argument = resolved
		}
		switch argument {
		case "-h", "--help":
			if hasExplicitValue {
				return cliArguments{}, fmt.Errorf("argument -h/--help: ignored explicit argument %s", pythonStringRepr(explicitValue))
			}
			arguments.Help = true
			return arguments, nil
		case "--version", "--diagnose", "--json":
			if hasExplicitValue {
				return cliArguments{}, fmt.Errorf("argument %s: ignored explicit argument %s", argument, pythonStringRepr(explicitValue))
			}
			switch argument {
			case "--version":
				arguments.Version = true
			case "--diagnose":
				arguments.Diagnose = true
			case "--json":
				arguments.JSON = true
			}
		case "--prompt":
			if hasExplicitValue {
				prompt := explicitValue
				arguments.Prompt = &prompt
				continue
			}
			if index+1 >= len(argv) || strings.HasPrefix(argv[index+1], "-") {
				return cliArguments{}, errors.New("argument --prompt: expected one argument")
			}
			index++
			prompt := argv[index]
			arguments.Prompt = &prompt
		default:
			unknown = append(unknown, argument)
		}
	}
	if len(unknown) > 0 {
		return cliArguments{}, fmt.Errorf("unrecognized arguments: %s", strings.Join(unknown, " "))
	}
	if arguments.JSON && arguments.Prompt == nil {
		return cliArguments{}, errors.New("--json requires --prompt")
	}
	if arguments.Prompt != nil && !arguments.JSON {
		return cliArguments{}, errors.New("--prompt requires --json")
	}
	if arguments.Diagnose && (arguments.Prompt != nil || arguments.JSON) {
		return cliArguments{}, errors.New("--diagnose cannot be combined with --prompt or --json")
	}
	return arguments, nil
}

var longArguments = []string{"--help", "--version", "--diagnose", "--prompt", "--json"}

// pythonStringRepr 覆盖 argparse 在错误消息中使用的短字符串 repr。
func pythonStringRepr(value string) string {
	quote := '\''
	if strings.ContainsRune(value, '\'') && !strings.ContainsRune(value, '"') {
		quote = '"'
	}
	var result strings.Builder
	result.WriteRune(quote)
	for _, character := range value {
		switch character {
		case '\\':
			result.WriteString(`\\`)
		case '\n':
			result.WriteString(`\n`)
		case '\r':
			result.WriteString(`\r`)
		case '\t':
			result.WriteString(`\t`)
		default:
			if character == quote {
				result.WriteRune('\\')
				result.WriteRune(character)
			} else if unicode.IsPrint(character) {
				result.WriteRune(character)
			} else if character <= 0xff {
				fmt.Fprintf(&result, `\x%02x`, character)
			} else if character <= 0xffff {
				fmt.Fprintf(&result, `\u%04x`, character)
			} else {
				fmt.Fprintf(&result, `\U%08x`, character)
			}
		}
	}
	result.WriteRune(quote)
	return result.String()
}

func resolveLongArgument(argument string) (string, error) {
	if !strings.HasPrefix(argument, "--") || argument == "--" {
		return argument, nil
	}
	for _, candidate := range longArguments {
		if argument == candidate {
			return candidate, nil
		}
	}
	matches := make([]string, 0, 1)
	for _, candidate := range longArguments {
		if strings.HasPrefix(candidate, argument) {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("ambiguous option: %s could match %s", argument, strings.Join(matches, ", "))
	}
	return argument, nil
}

func printCLIHelp(writer io.Writer) {
	fmt.Fprintln(writer, cliUsage)
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "options:")
	fmt.Fprintln(writer, "  -h, --help     show this help message and exit")
	fmt.Fprintln(writer, "  --version")
	fmt.Fprintln(writer, "  --diagnose")
	fmt.Fprintln(writer, "  --prompt TEXT")
	fmt.Fprintln(writer, "  --json")
}

func printCLIUsageError(writer io.Writer, err error) {
	fmt.Fprintln(writer, cliUsage)
	fmt.Fprintf(writer, "nanocode: error: %v\n", err)
}
