"""
Test run_code Tool

Tests that verify the multi-language code execution functionality of the MCP server.

Test Scenarios:
1. Python code execution
2. JavaScript code execution  
3. Golang code execution
4. Error handling for each language
5. Timeout handling
"""

import time

import pytest

from mcp_client import (
    create_mcp_client,
    get_execution_result,
    get_error_message,
    is_tool_result_error,
)


@pytest.fixture(autouse=True)
def _require_code_tool(available_tools):
    assert "run_code" in available_tools, "run_code must be registered in every mode"


# =============================================================================
# Python Tests
# =============================================================================

@pytest.mark.python
class TestPythonCodeBasicExecution:
    """Test basic Python code execution."""

    def test_simple_print_should_return_output(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Execute a simple print statement.

        Expected:
        - Code should execute successfully.
        - Output should contain the printed text.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        response = client.call_tool(
            "run_code",
            {"language": "python", "code": "print('Hello from Python!')"}
        )

        assert get_execution_result(response)["exit"] == 0, (
            f"Expected success, got error: {get_error_message(response)}"
        )

        content = get_execution_result(response)["stdout"]
        assert "Hello from Python!" in content, (
            f"Expected 'Hello from Python!' in output, got: {content}"
        )

    def test_multiple_print_statements(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Execute multiple print statements.

        Expected:
        - All print outputs should be captured.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
print('Line 1')
print('Line 2')
print('Line 3')
"""
        response = client.call_tool("run_code", {"language": "python", "code": code})

        assert get_execution_result(response)["exit"] == 0, (
            f"Expected success, got error: {get_error_message(response)}"
        )

        content = get_execution_result(response)["stdout"]
        assert "Line 1" in content
        assert "Line 2" in content
        assert "Line 3" in content


@pytest.mark.python
class TestPythonCodeMathOperations:
    """Test Python mathematical operations."""

    def test_basic_arithmetic(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Basic arithmetic operations.

        Expected:
        - Calculations should be correct.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
result = 10 + 20 * 3 - 5
print(f'Result: {result}')
"""
        response = client.call_tool("run_code", {"language": "python", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "Result: 65" in content

    def test_math_functions(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Using math module functions.

        Expected:
        - Math functions should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
import math
print(f'sqrt(16) = {math.sqrt(16)}')
print(f'pi = {math.pi:.5f}')
"""
        response = client.call_tool("run_code", {"language": "python", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "sqrt(16) = 4.0" in content
        assert "3.14159" in content


@pytest.mark.python
class TestPythonCodeDataStructures:
    """Test Python data structure operations."""

    def test_list_operations(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: List creation and manipulation.

        Expected:
        - List operations should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
numbers = [1, 2, 3, 4, 5]
numbers.append(6)
print(f'List: {numbers}')
print(f'Sum: {sum(numbers)}')
"""
        response = client.call_tool("run_code", {"language": "python", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "[1, 2, 3, 4, 5, 6]" in content
        assert "Sum: 21" in content

    def test_dict_operations(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Dictionary creation and manipulation.

        Expected:
        - Dict operations should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
data = {'name': 'test', 'value': 42}
data['new_key'] = 'new_value'
print(f'Keys: {list(data.keys())}')
"""
        response = client.call_tool("run_code", {"language": "python", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "name" in content
        assert "new_key" in content


@pytest.mark.python
class TestPythonCodeFunctions:
    """Test Python function definitions and calls."""

    def test_function_definition_and_call(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Define and call a function.

        Expected:
        - Function should be defined and called correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
def greet(name):
    return f'Hello, {name}!'

result = greet('MCP')
print(result)
"""
        response = client.call_tool("run_code", {"language": "python", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "Hello, MCP!" in content

    def test_recursive_function(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Recursive function (factorial).

        Expected:
        - Recursive function should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
def factorial(n):
    if n <= 1:
        return 1
    return n * factorial(n - 1)

print(f'5! = {factorial(5)}')
"""
        response = client.call_tool("run_code", {"language": "python", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "5! = 120" in content


@pytest.mark.python
class TestPythonCodeErrorHandling:
    """Test Python error handling."""

    def test_syntax_error_should_be_reported(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Code with syntax error.

        Expected:
        - Error should be reported clearly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
def broken_function(
    print('missing closing paren')
"""
        response = client.call_tool("run_code", {"language": "python", "code": code})

        result = get_execution_result(response)
        assert result["exit"] != 0
        assert "syntax" in result["stderr"].lower(), result

    def test_runtime_error_should_be_reported(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Code that raises a runtime error.

        Expected:
        - Runtime error should be captured.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
result = 1 / 0
print(result)
"""
        response = client.call_tool("run_code", {"language": "python", "code": code})

        result = get_execution_result(response)
        assert result["exit"] != 0
        assert "ZeroDivisionError" in result["stderr"]

    def test_try_except_block(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Code with try-except block.

        Expected:
        - Exception handling should work.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
try:
    result = 1 / 0
except ZeroDivisionError:
    print('Caught division by zero!')
"""
        response = client.call_tool("run_code", {"language": "python", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "Caught division by zero!" in content


# =============================================================================
# JavaScript Tests
# =============================================================================

@pytest.mark.javascript
class TestJavaScriptCodeBasicExecution:
    """Test basic JavaScript code execution."""

    def test_simple_console_log(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Execute a simple console.log statement.

        Expected:
        - Code should execute successfully.
        - Output should contain the logged text.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        response = client.call_tool(
            "run_code",
            {"language": "javascript", "code": "console.log('Hello from JavaScript!')"}
        )

        assert get_execution_result(response)["exit"] == 0, (
            f"Expected success, got error: {get_error_message(response)}"
        )

        content = get_execution_result(response)["stdout"]
        assert "Hello from JavaScript!" in content

    def test_multiple_console_logs(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Execute multiple console.log statements.

        Expected:
        - All logs should be captured.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
console.log('Line 1');
console.log('Line 2');
console.log('Line 3');
"""
        response = client.call_tool("run_code", {"language": "javascript", "code": code})

        assert get_execution_result(response)["exit"] == 0

        content = get_execution_result(response)["stdout"]
        assert "Line 1" in content
        assert "Line 2" in content
        assert "Line 3" in content


@pytest.mark.javascript
class TestJavaScriptCodeMathOperations:
    """Test JavaScript mathematical operations."""

    def test_basic_arithmetic(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Basic arithmetic operations.

        Expected:
        - Calculations should be correct.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
const result = 10 + 20 * 3 - 5;
console.log('Result:', result);
"""
        response = client.call_tool("run_code", {"language": "javascript", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert content == "Result: 65\n"

    def test_math_functions(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Using Math object functions.

        Expected:
        - Math functions should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
console.log('sqrt(16) =', Math.sqrt(16));
console.log('PI =', Math.PI.toFixed(5));
console.log('sin(0) =', Math.sin(0));
"""
        response = client.call_tool("run_code", {"language": "javascript", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "sqrt(16) = 4" in content
        assert "3.14159" in content


@pytest.mark.javascript
class TestJavaScriptCodeDataStructures:
    """Test JavaScript data structure operations."""

    def test_array_operations(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Array creation and manipulation.

        Expected:
        - Array operations should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
const numbers = [1, 2, 3, 4, 5];
numbers.push(6);
console.log('Array:', JSON.stringify(numbers));
console.log('Sum:', numbers.reduce((a, b) => a + b, 0));
console.log('Length:', numbers.length);
"""
        response = client.call_tool("run_code", {"language": "javascript", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert content == "Array: [1,2,3,4,5,6]\nSum: 21\nLength: 6\n"

    def test_object_operations(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Object creation and manipulation.

        Expected:
        - Object operations should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
const data = {name: 'test', value: 42};
data.newKey = 'new_value';
console.log('Keys:', Object.keys(data));
console.log('Values:', Object.values(data));
"""
        response = client.call_tool("run_code", {"language": "javascript", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "name" in content
        assert "newKey" in content


@pytest.mark.javascript
class TestJavaScriptCodeFunctions:
    """Test JavaScript function definitions and calls."""

    def test_function_definition_and_call(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Define and call a function.

        Expected:
        - Function should be defined and called correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
function greet(name) {
    return `Hello, ${name}!`;
}

const result = greet('MCP');
console.log(result);
"""
        response = client.call_tool("run_code", {"language": "javascript", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "Hello, MCP!" in content

    def test_arrow_function(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Arrow function usage.

        Expected:
        - Arrow function should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
const square = x => x ** 2;
const numbers = [1, 2, 3, 4, 5];
const squared = numbers.map(square);
console.log('Squared:', JSON.stringify(squared));
"""
        response = client.call_tool("run_code", {"language": "javascript", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert content == "Squared: [1,4,9,16,25]\n"


@pytest.mark.javascript
class TestJavaScriptCodeErrorHandling:
    """Test JavaScript error handling."""

    def test_syntax_error_should_be_reported(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Code with syntax error.

        Expected:
        - Error should be reported clearly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
function broken( {
    console.log('missing closing paren');
"""
        response = client.call_tool("run_code", {"language": "javascript", "code": code})

        result = get_execution_result(response)
        assert result["exit"] != 0
        assert "syntax" in result["stderr"].lower(), result

    def test_runtime_error_should_be_reported(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Code that throws a runtime error.

        Expected:
        - Runtime error should be captured.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
throw new Error('Intentional error');
"""
        response = client.call_tool("run_code", {"language": "javascript", "code": code})

        result = get_execution_result(response)
        assert result["exit"] != 0
        assert "Error: Intentional error" in result["stderr"]

    def test_try_catch_block(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Code with try-catch block.

        Expected:
        - Exception handling should work.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
try {
    throw new Error('Test error');
} catch (e) {
    console.log('Caught error:', e.message);
}
"""
        response = client.call_tool("run_code", {"language": "javascript", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "Caught error:" in content


# =============================================================================
# Golang Tests
# =============================================================================

@pytest.mark.golang
class TestGolangCodeBasicExecution:
    """Test basic Golang code execution."""

    def test_simple_print(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Execute a simple fmt.Println statement.

        Expected:
        - Code should execute successfully.
        - Output should contain the printed text.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
package main

import "fmt"

func main() {
    fmt.Println("Hello from Golang!")
}
"""
        response = client.call_tool(
            "run_code",
            {"language": "golang", "code": code}
        )

        assert get_execution_result(response)["exit"] == 0, (
            f"Expected success, got error: {get_error_message(response)}"
        )

        content = get_execution_result(response)["stdout"]
        assert "Hello from Golang!" in content

    def test_multiple_print_statements(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Execute multiple print statements.

        Expected:
        - All print outputs should be captured.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
package main

import "fmt"

func main() {
    fmt.Println("Line 1")
    fmt.Println("Line 2")
    fmt.Println("Line 3")
}
"""
        response = client.call_tool("run_code", {"language": "golang", "code": code})

        assert get_execution_result(response)["exit"] == 0

        content = get_execution_result(response)["stdout"]
        assert "Line 1" in content
        assert "Line 2" in content
        assert "Line 3" in content


@pytest.mark.golang
class TestGolangCodeMathOperations:
    """Test Golang mathematical operations."""

    def test_basic_arithmetic(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Basic arithmetic operations.

        Expected:
        - Calculations should be correct.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
package main

import "fmt"

func main() {
    result := 10 + 20*3 - 5
    fmt.Printf("Result: %d\\n", result)
}
"""
        response = client.call_tool("run_code", {"language": "golang", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "Result: 65" in content

    def test_math_functions(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Using math package functions.

        Expected:
        - Math functions should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
package main

import (
    "fmt"
    "math"
)

func main() {
    fmt.Printf("sqrt(16) = %.1f\\n", math.Sqrt(16))
    fmt.Printf("Pi = %.5f\\n", math.Pi)
}
"""
        response = client.call_tool("run_code", {"language": "golang", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "sqrt(16) = 4.0" in content
        assert "3.14159" in content


@pytest.mark.golang
class TestGolangCodeDataStructures:
    """Test Golang data structure operations."""

    def test_slice_operations(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Slice creation and manipulation.

        Expected:
        - Slice operations should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
package main

import "fmt"

func main() {
    numbers := []int{1, 2, 3, 4, 5}
    numbers = append(numbers, 6)
    fmt.Printf("Slice: %v\\n", numbers)
    
    sum := 0
    for _, n := range numbers {
        sum += n
    }
    fmt.Printf("Sum: %d\\n", sum)
}
"""
        response = client.call_tool("run_code", {"language": "golang", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert content == "Slice: [1 2 3 4 5 6]\nSum: 21\n"

    def test_map_operations(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Map creation and manipulation.

        Expected:
        - Map operations should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
package main

import "fmt"

func main() {
    data := map[string]interface{}{
        "name":  "test",
        "value": 42,
    }
    data["newKey"] = "new_value"
    
    for k, v := range data {
        fmt.Printf("%s: %v\\n", k, v)
    }
}
"""
        response = client.call_tool("run_code", {"language": "golang", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "name" in content
        assert "newKey" in content


@pytest.mark.golang
class TestGolangCodeFunctions:
    """Test Golang function definitions and calls."""

    def test_function_definition_and_call(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Define and call a function.

        Expected:
        - Function should be defined and called correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
package main

import "fmt"

func greet(name string) string {
    return fmt.Sprintf("Hello, %s!", name)
}

func main() {
    result := greet("MCP")
    fmt.Println(result)
}
"""
        response = client.call_tool("run_code", {"language": "golang", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "Hello, MCP!" in content

    def test_recursive_function(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Recursive function (factorial).

        Expected:
        - Recursive function should work correctly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
package main

import "fmt"

func factorial(n int) int {
    if n <= 1 {
        return 1
    }
    return n * factorial(n-1)
}

func main() {
    fmt.Printf("5! = %d\\n", factorial(5))
}
"""
        response = client.call_tool("run_code", {"language": "golang", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "5! = 120" in content


@pytest.mark.golang
class TestGolangCodeErrorHandling:
    """Test Golang error handling."""

    def test_syntax_error_should_be_reported(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Code with syntax error.

        Expected:
        - Error should be reported clearly.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
package main

func main() {
    fmt.Println("missing import"
}
"""
        response = client.call_tool("run_code", {"language": "golang", "code": code})

        result = get_execution_result(response)
        assert result["exit"] != 0
        assert "syntax" in result["stderr"].lower(), result

    def test_error_handling_with_recover(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Code with panic and recover.

        Expected:
        - Panic recovery should work.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
package main

import "fmt"

func main() {
    defer func() {
        if r := recover(); r != nil {
            fmt.Println("Recovered from:", r)
        }
    }()
    
    panic("intentional panic")
}
"""
        response = client.call_tool("run_code", {"language": "golang", "code": code})

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "Recovered from:" in content


# =============================================================================
# Common Tests
# =============================================================================

@pytest.mark.common
class TestRunCodeCommon:
    """Test common run_code functionality."""

    def test_unsupported_language_should_error(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Request execution with unsupported language.

        Expected:
        - Should return an error about unsupported language.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        response = client.call_tool(
            "run_code",
            {"language": "unsupported_lang", "code": "print('test')"}
        )

        assert is_tool_result_error(response), response
        message = get_error_message(response)
        assert "unsupported" in message.lower()
        assert "unsupported_lang" in message

    @pytest.mark.python
    def test_code_with_explicit_timeout(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Execute code with explicit timeout.

        Expected:
        - Code should complete within timeout.
        """
        client = create_mcp_client(mcp_url, token=valid_token)

        code = """
import time
time.sleep(1)
print('Done sleeping')
"""
        response = client.call_tool(
            "run_code",
            {"language": "python", "code": code, "timeout": 30}
        )

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "Done sleeping" in content


@pytest.mark.common
class TestCodeEdgeCases:
    """Edge cases for code execution across languages."""

    @pytest.mark.python
    def test_python_unicode_output(self, mcp_url: str, valid_token: str):
        """Unicode characters should round-trip correctly."""
        client = create_mcp_client(mcp_url, token=valid_token)

        response = client.call_tool(
            "run_code",
            {"language": "python", "code": "print('中文测试 🎉 émojis')"}
        )

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "中文测试" in content

    @pytest.mark.python
    def test_python_empty_output(self, mcp_url: str, valid_token: str):
        """Code that produces no output."""
        client = create_mcp_client(mcp_url, token=valid_token)

        response = client.call_tool(
            "run_code",
            {"language": "python", "code": "x = 1 + 1"}
        )

        result = get_execution_result(response)
        assert result["exit"] == 0
        assert result["stdout"] == result["stderr"] == ""

    @pytest.mark.python
    def test_python_timeout_exceeded(self, mcp_url: str, valid_token: str):
        """Timeout must terminate running code, not just return a plausible wrapper."""
        client = create_mcp_client(mcp_url, token=valid_token)
        started = time.monotonic()
        response = client.call_tool(
            "run_code",
            {"language": "python", "code": "import time\nprint('started', flush=True)\ntime.sleep(30)\nprint('must_not_finish')", "timeout": 3},
            timeout=30,
        )

        result = get_execution_result(response)
        assert result["exit"] == 124
        assert "timeout" in result["stderr"].lower()
        assert result["stdout"] == "started\n"
        assert time.monotonic() - started < 20

    @pytest.mark.python
    def test_python_mixed_stdout_stderr(self, mcp_url: str, valid_token: str):
        """Code writing to both stdout and stderr."""
        client = create_mcp_client(mcp_url, token=valid_token)

        code = "import sys\nprint('stdout_msg')\nprint('stderr_msg', file=sys.stderr)"
        response = client.call_tool(
            "run_code",
            {"language": "python", "code": code}
        )

        result = get_execution_result(response)
        assert result["exit"] == 0
        assert result["stdout"] == "stdout_msg\n"
        assert result["stderr"] == "stderr_msg\n"

    @pytest.mark.javascript
    def test_javascript_empty_output(self, mcp_url: str, valid_token: str):
        """JS code that produces no output."""
        client = create_mcp_client(mcp_url, token=valid_token)

        response = client.call_tool(
            "run_code",
            {"language": "javascript", "code": "const x = 1 + 1;"}
        )

        result = get_execution_result(response)
        assert result["exit"] == 0
        assert result["stdout"] == result["stderr"] == ""

    @pytest.mark.golang
    def test_golang_unicode_output(self, mcp_url: str, valid_token: str):
        """Go printing Unicode."""
        client = create_mcp_client(mcp_url, token=valid_token)

        code = 'package main\nimport "fmt"\nfunc main() { fmt.Println("你好 Go") }'
        response = client.call_tool(
            "run_code",
            {"language": "golang", "code": code}
        )

        assert get_execution_result(response)["exit"] == 0
        content = get_execution_result(response)["stdout"]
        assert "你好 Go" in content


@pytest.mark.common
@pytest.mark.parametrize("language,code,expected_exit", [
    pytest.param("python", "import sys\nprint('before exit', flush=True)\nsys.exit(23)", 23, marks=pytest.mark.python),
    pytest.param("javascript", "console.log('before exit'); process.exitCode = 23;", 23, marks=pytest.mark.javascript),
    pytest.param("golang", 'package main\nimport ("fmt"; "os")\nfunc main(){fmt.Println("before exit");os.Exit(1)}', 1, marks=pytest.mark.golang),
])
def test_explicit_process_exit_is_preserved(mcp_url, valid_token, language, code, expected_exit):
    client = create_mcp_client(mcp_url, token=valid_token)
    result = get_execution_result(client.call_tool("run_code", {"language": language, "code": code}))
    assert result["exit"] == expected_exit, result
    assert result["stdout"] == "before exit\n"


if __name__ == "__main__":
    pytest.main([__file__, "-v"])
