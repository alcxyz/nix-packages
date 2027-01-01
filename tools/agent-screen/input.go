package main

import (
	"fmt"
	"strconv"
)

// mouseSteps turns a mouse command into what the mouse does.
func mouseSteps(command string, args []string) ([]step, error) {
	button := "left"
	switch command {
	case "move", "click", "double-click", "drag", "down", "up", "scroll":
	default:
		return nil, fmt.Errorf("unknown command %q, see agent-screen -help", command)
	}
	if command == "click" && len(args) == 3 {
		button, args = args[2], args[:2]
		if _, ok := buttons[button]; !ok {
			return nil, fmt.Errorf("no mouse button %q", button)
		}
	}
	numbers := make([]int, len(args))
	for i, arg := range args {
		n, err := strconv.Atoi(arg)
		if err != nil {
			return nil, fmt.Errorf("%s needs whole numbers, not %q", command, arg)
		}
		numbers[i] = n
	}
	wrong := len(numbers) != 2
	switch command {
	case "drag":
		wrong = len(numbers) < 4 || len(numbers)%2 != 0
	case "scroll":
		wrong = len(numbers) != 3
	}
	if wrong {
		return nil, fmt.Errorf("%s does not take %d numbers, see agent-screen -help", command, len(numbers))
	}
	move := step{Kind: "move", X: numbers[0], Y: numbers[1]}
	down, up := step{Kind: "down", Button: button}, step{Kind: "up", Button: button}
	switch command {
	case "move":
		return []step{move}, nil
	case "click":
		return []step{move, down, up}, nil
	case "double-click":
		return []step{move, down, up, down, up}, nil
	case "down":
		return []step{move, down}, nil
	case "up":
		move.Kind = "glide"
		return []step{move, up}, nil
	case "scroll":
		if numbers[2] < -100 || numbers[2] > 100 {
			return nil, fmt.Errorf("scroll takes up to 100 notches, not %d", numbers[2])
		}
		return []step{move, {Kind: "scroll", Amount: numbers[2]}}, nil
	}
	steps := []step{move, down}
	for i := 2; i < len(numbers); i += 2 {
		steps = append(steps, step{Kind: "glide", X: numbers[i], Y: numbers[i+1]})
	}
	return append(steps, up), nil
}
