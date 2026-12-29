package exec

// BashCall builds the argv for invoking bash -c with command and optional
// positional arguments bound to $1, $2, ... with $0 set to the shell path.
func BashCall(command string, args []string) []string {
	bashPath := BashPath()
	argv := make([]string, 0, 3+len(args)+1)
	argv = append(argv, bashPath, "-c", command)
	if len(args) > 0 {
		argv = append(argv, bashPath)
		argv = append(argv, args...)
	}
	return argv
}
