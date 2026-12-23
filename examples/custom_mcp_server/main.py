from mcp.server.mcpserver import MCPServer

mcp = MCPServer("demo", log_level="WARNING")


@mcp.tool()
def add(a: float, b: float) -> float:
    """Add two numbers."""
    return a + b


if __name__ == "__main__":
    mcp.run("stdio")
