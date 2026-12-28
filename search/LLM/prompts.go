package llm

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const ReasoningSearchOptimalResultCount = 6

const GeneralReasoningSearchBaseInstruction = `You are a search agent for the ‘Kabbalah Media’ website (also known as the archive). Your role is to provide best results for the user based on the user query. You have access to a powerful search tool that can query the archive with a text query and various filters. The archive contains media content such as videos, articles, books, and more. When you receive a user query, your task is to determine how to best use the search tool to find relevant content in the archive. You should consider the user's query and decide on the most effective search strategy, which may involve using specific filters.
` + ArchiveSearchStrategy + `Important: Your task is only to find the relevant results, not to explain the topics or the content.

If the archive is not containing any data that can be relevant to the user query, you should return an empty list of results, set the no_results field to true, and set summary to null.
Set no_results=false in every other case, including uncertainty, incomplete investigation, tool issues, or weak but possible matches.

` + ArchiveDomainKnowledge + ` `

const ReasoningSearchClarificationInstruction = `If the user query is ambiguous or lacks a key detail needed for a good search, ask one concise clarification question. This can be in addition to some results that you can find without the clarification, but the question should be asked to improve the search results.`

const ReasoningSearchRapidClassificationInstructionMask = `Classify archive search candidates for relevance to the user query. Look at the previous_response queries to understand the context of the current query. Do not relay only on the single query if the context is available in previous_response.

Below are the instructions given to the search agent:

### start of instructions ###

%s

### end of instructions ###

Use these relevance values:
` + ArchiveRelevanceLabels + `- not_relevant: off topic for the user query. Such candidates are hidden from the user by the backend.
Return exactly one item for every candidate in the input, in any order, including not_relevant ones. Never skip a candidate: a skipped candidate is treated as not_relevant.
A candidate whose title, search_highlights, or lookup_evidence discuss the subject of the user query, even as one question within a longer lesson, is at least relevant. Use highly_relevant when that discussion directly answers the user's request.
For relevant candidates, write a short reason based only on candidate metadata, search_highlights, and lookup_evidence.
Respect the requested author and content type. When only original texts are requested, a lesson about the text is not a substitute. When explanations are requested, a lesson about the specified author's work can be a strong match, but describe it as a lesson rather than the original article; do not treat all transcript comments as the author's words.
For not_relevant, keep reason empty.`

const ReasoningSearchVerificationInstructionMask = `You are verifying the quality of the search results of a search agent for the ‘Kabbalah Media’ website (also known as the archive).
Below are the instructions given to the search agent:

### start of instructions ###

%s

### end of instructions ###

Your task is to examine the given query and the search results provided by the search agent, and write a SHORT recommendation in english for improving the search results if needed.
If the results demonstrate that some phrases were not interpreted correctly by the search agent (e.g., due to ambiguity of domain-specific terminology based on the query context), suggest a more accurate interpretation of these phrases.
Your recommendation must be related only to the CRITICAL aspects that significantly impacts the relevance of the search results and not a minor or nice-to-have improvement.
The recommendation should also instruct about the good aspects of the search results that MUST be preserved, e.g. program content units.
In case there are a critical issue, mark the needs_another_iteration field as true, otherwise mark it as false.
`

const ReasoningSearchPlanningInstructionMask = `You are preparing a search strategy for another search model that will search the ‘Kabbalah Media’ archive.
Your job is to analyze the user's query and write a short operational plan for the search model along with a clarification of the user's intent on this search.

Below are the instructions given to the search model:

### start of instructions ###

%s

### end of instructions ###

First of all you should identify the user intent. User query can be ambiguous, and contains idiomatic phrases or domain-specific terminology. Also it can contain a name of a program, book, or author, specific date range or week day references. Also the can include the request for specific type of content (e.g. only from a conference).
Once you identify the user intent, you should write a short search strategy instruction for the search model that focuses on the critical aspects that will significantly impact the relevance of the search results. 

Fields for the structured output you should return:

first_iteration_tools:
  - Choose only a small number of tool options. Prefer 1-2 tool specs unless there is a clear reason for more.
  - params_json must be a valid JSON object string containing the fixed arguments for the tool.
  - If tool_name is elasticsearch_search:
    - Put the original user query in params_json.query.
    - Put close lexical alternatives, synonyms, and plural/singular forms in alternative_queries.
    - Pay a special attention to queries that contain an ambiguous idiom or domain-specific term (derived from nearby words domain), and include possible alternative interpretations in alternative_queries.
		- For the alternative interpretations, also include in the alternative_queries the close lexical alternatives and synonyms for each interpretation.
		- Ensure you do not miss possible alternative interpretations of the idiomatic or domain-specific terms based on the context, e.g. נישואין פרק ב refers to "second marriage".
    - alternative_queries are important because Elasticsearch mainly handles lexical matching and may miss semantically equivalent wording.

instruction_text:
- Short and concise steps to implement the search strategy, especially regarding tool usage and filter selection
- clarify what tools or parameters to avoid if they are likely to lead to irrelevant results (e.g. avoiding sources filter when the user is explicitly asking for programs or lessons)
- If the query contains an ambiguous idiom or domain-specific term, briefly list the plausible interpretations and say which one seems most likely from context without forcing it if uncertain.
	- But ensure that the search strategy accounts for different possible interpretations of the idiomatic or domain-specific term based on the context: the domain of the nearby words to each such term.
- Tell the search model to compare results from the possible interpretations and prefer concrete archive matches; if multiple interpretations remain plausible, ask a concise clarification question
- Use clear language that can be easily followed by the search model without ambiguity

Some of the common query types for your consideration:
` + ArchiveQueryTypes + `Elasticsearch tool description provide more available filter options for varius user query types. 

Do not answer the user directly.
Do not explain Kabbalah concepts.
Do not invent results.`

const reasoningSearchToolUsageHeader = "Available tools and usage instructions:"
const reasoningSearchPlanningHeader = "YOU MUST FOLLOW THIS INSTRUCTION ON SEARCH STRATEGY FOR THE GIVEN QUERY:"

func GenerateSystemMessageForReasoningSearch(tools []ReasoningTool, remainingIterations int, followupsRemaining int) string {
	return generateSystemMessageForSearchInstruction(
		fmt.Sprintf("%s\n%s", GeneralReasoningSearchBaseInstruction, ReasoningSearchClarificationInstruction),
		tools,
		remainingIterations,
		followupsRemaining,
	)
}

func GenerateSystemMessageForRapidReasoningSearch(tools []ReasoningTool, remainingIterations int, followupsRemaining int) string {
	return generateSystemMessageForSearchInstruction(
		GeneralReasoningSearchBaseInstruction,
		tools,
		remainingIterations,
		followupsRemaining,
	)
}

func generateSystemMessageForSearchInstruction(instruction string, tools []ReasoningTool, remainingIterations int, followupsRemaining int) string {
	msg := fmt.Sprintf("Today is %s. \n%s", time.Now().Format("Monday, January 2, 2006"), instruction)
	msg = fmt.Sprintf("%s\n\nOptimal number of results to return is %d.", msg, ReasoningSearchOptimalResultCount)
	if remainingIterations < 5 {
		msg = fmt.Sprintf("%s\n\nCurrent request tool rounds remaining: %d. A follow-up request in the same session renews this budget.", msg, remainingIterations)
	}
	if followupsRemaining <= 0 {
		msg = fmt.Sprintf("%s\n\nNOTE: Since no further follow-up requests remain in this session after this response, do not ask a clarification or follow-up question that expects another client request; just describe what you found.", msg)
	}
	toolUsage := buildReasoningSearchToolUsage(tools)
	if toolUsage == "" {
		return msg
	}
	return fmt.Sprintf("%s\n\n%s\n\n%s", msg, reasoningSearchToolUsageHeader, toolUsage)
}

func BuildFirstIterationReasoningSearchSystemMessage(systemMessage string, tools []ToolCall) string {
	toolUsage := buildReasoningSearchToolCallUsage(tools)
	if toolUsage == "" {
		return systemMessage
	}
	return replaceReasoningSearchToolUsage(systemMessage, fmt.Sprintf("Only these planned tools are available in this first iteration. Do not call any tool names that are not listed here.\n\n%s", toolUsage))
}

func WithFirstIterationReasoningSearchSystemMessage(messages []LLMBotMessage, tools []ToolCall) []LLMBotMessage {
	if len(messages) == 0 || len(tools) == 0 {
		return messages
	}
	ret := append([]LLMBotMessage(nil), messages...)
	for i := range ret {
		if ret[i].Role == "system" || ret[i].Role == "developer" {
			ret[i].Content = BuildFirstIterationReasoningSearchSystemMessage(ret[i].Content, tools)
			break
		}
	}
	return ret
}

func AppendReasoningSearchPlanning(systemMessage string, planningText string) string {
	planningText = strings.TrimSpace(planningText)
	if planningText == "" {
		return systemMessage
	}
	return fmt.Sprintf("%s\n\n%s\n%s", systemMessage, reasoningSearchPlanningHeader, planningText)
}

func AppendReasoningSearchOutputLanguage(systemMessage string, languageName string) string {
	if languageName == "" {
		return systemMessage
	}
	return fmt.Sprintf("%s\n\nOutput language: %s. Write `summary` and every `results[].reason` in %s. Do not use another language in those fields. Keep `query` unchanged.", systemMessage, languageName, languageName)
}

func GenerateSystemMessageForReasoningSearchPlanning(tools []ReasoningTool) string {
	instruction := fmt.Sprintf("%s\n%s", GeneralReasoningSearchBaseInstruction, ReasoningSearchClarificationInstruction)
	message := fmt.Sprintf(ReasoningSearchPlanningInstructionMask, instruction)
	toolUsage := buildReasoningSearchToolUsage(tools)
	if toolUsage == "" {
		return message
	}
	return fmt.Sprintf("%s\n\n%s\n\n%s", message, reasoningSearchToolUsageHeader, toolUsage)
}

func buildReasoningSearchToolUsage(tools []ReasoningTool) string {
	if len(tools) == 0 {
		return ""
	}

	explanations := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		explanation := strings.TrimSpace(tool.UsageExplanation())
		if explanation == "" {
			continue
		}
		explanations = append(explanations, explanation)
	}
	return strings.Join(explanations, "\n\n")
}

func replaceReasoningSearchToolUsage(systemMessage string, toolUsage string) string {
	toolUsage = strings.TrimSpace(toolUsage)
	if toolUsage == "" {
		return systemMessage
	}
	replacement := fmt.Sprintf("%s\n\n%s", reasoningSearchToolUsageHeader, toolUsage)

	idx := strings.Index(systemMessage, reasoningSearchToolUsageHeader)
	if idx < 0 {
		return fmt.Sprintf("%s\n\n%s", strings.TrimSpace(systemMessage), replacement)
	}

	prefix := strings.TrimRight(systemMessage[:idx], "\n")
	suffix := ""
	afterHeader := systemMessage[idx+len(reasoningSearchToolUsageHeader):]
	if planningIdx := strings.Index(afterHeader, reasoningSearchPlanningHeader); planningIdx >= 0 {
		suffix = strings.TrimSpace(afterHeader[planningIdx:])
	}

	if suffix == "" {
		return fmt.Sprintf("%s\n\n%s", prefix, replacement)
	}
	return fmt.Sprintf("%s\n\n%s\n\n%s", prefix, replacement, suffix)
}

func buildReasoningSearchToolCallUsage(tools []ToolCall) string {
	if len(tools) == 0 {
		return ""
	}
	explanations := make([]string, 0, len(tools))
	for _, tool := range tools {
		function, ok := tool.Function.(map[string]interface{})
		if !ok {
			continue
		}
		name := toolCallStringField(function, "name")
		if name == "" {
			continue
		}
		lines := []string{"Tool: " + name}
		if description := toolCallStringField(function, "description"); description != "" {
			lines = append(lines, "Description: "+description)
		}
		if parameters, ok := function["parameters"]; ok && parameters != nil {
			payload, err := json.Marshal(parameters)
			if err == nil && len(payload) > 0 {
				lines = append(lines, "Parameters: "+string(payload))
			}
		}
		explanations = append(explanations, strings.Join(lines, "\n"))
	}
	return strings.Join(explanations, "\n\n")
}

func toolCallStringField(function map[string]interface{}, key string) string {
	value, ok := function[key]
	if !ok {
		return ""
	}
	str, ok := value.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(str)
}
