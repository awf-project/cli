package workflow

// WorkingDirKey is the agent-options map key that carries the resolved working
// directory of an agent step. The execution service fills it from the step's
// `dir` field, and every CLI provider runs its child process there.
//
// A tool that resolves its project from the working directory therefore sees the
// directory the step works on: opencode reads the repository's AGENTS.md and the
// skills under .opencode/skills, .agents/skills and .claude/skills.
const WorkingDirKey = "working_dir"
