#!/usr/bin/env python3
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
"""Bounded Dockerfile download and npm package check; unsupported shell syntax fails closed."""

import posixpath
import re
import shlex
import sys
from dataclasses import dataclass, field
from pathlib import Path


# BuildKit continues a line on a backslash followed only by spaces or tabs, unless that
# backslash is itself escaped; an escaped one is refused rather than modelled. Leading
# whitespace before a parser directive is ignored by BuildKit.
CONTINUATION = re.compile(r"\\[ \t]*$")
DOUBLE_BACKSLASH = re.compile(r"\\\\[ \t]*$")
ESCAPE_DIRECTIVE = re.compile(r"^\s*#\s*escape\s*=\s*(?!\\)\S", re.M | re.I)
ODD_WHITESPACE = re.compile(r"[^\S \t]")


def instructions(text):
    pending, start = "", 0
    for number, line in enumerate(text.split("\n"), 1):  # BuildKit splits on \n only
        line = line.rstrip("\r")  # BuildKit trims every trailing \r
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if DOUBLE_BACKSLASH.search(line):
            raise ValueError(f"line {number}: a line ending in two backslashes is unsupported")
        if not pending:
            start = number
        continuation = CONTINUATION.search(line)
        pending += line[:continuation.start()] if continuation else line
        if not continuation:
            parts = pending.strip().split(None, 1)
            name, body = parts[0], parts[1] if len(parts) == 2 else ""
            yield start, name.upper(), body.strip()
            pending = ""
    if pending:
        raise ValueError(f"unfinished Dockerfile continuation at line {start}")


@dataclass
class Token:
    value: str
    operator: bool = False
    raw: str = ""


def word_end(text, index, closing=""):
    quote = ""
    while index < len(text):
        char = text[index]
        if char == "\\" and quote != "'":
            index += 2
            continue
        if text.startswith("$(", index) and quote != "'":
            index = word_end(text, index + 2, ")") + 1
            continue
        if char == "`" and quote != "'":
            raise ValueError("backtick substitutions are unsupported; use a separate checked download")
        if char == quote:
            quote = ""
        elif not quote:
            if char in "\"'":
                quote = char
            elif closing and char == closing:
                return index
            elif closing and char == "(":
                index = word_end(text, index + 1, ")")
            elif not closing and (char.isspace() or char in ";&|()<>"):
                return index
        index += 1
    if quote or closing:
        raise ValueError("unterminated shell quote or substitution")
    return index


def tokenize(text):
    result, index = [], 0
    while index < len(text):
        if text[index].isspace():
            index += 1
            continue
        if text[index] == "#":
            break
        operator = re.match(r"&&|\|\||;;|>>|<<|>&|<&|[;&|()<>]", text[index:])
        if operator:
            value = operator[0]
            result.append(Token(value, True, value))
            index += len(value)
            continue
        end = word_end(text, index)
        raw = text[index:end]
        values = shlex.split(raw)
        if len(values) != 1:
            raise ValueError(f"unsupported shell word: {raw}")
        result.append(Token(values[0], False, raw))
        index = end
    return result


@dataclass
class Node:
    kind: str
    words: list = field(default_factory=list)
    children: list = field(default_factory=list)
    ops: list = field(default_factory=list)


class Parser:
    def __init__(self, tokens):
        self.tokens = tokens
        self.index = 0

    def at(self, *values):
        if self.index == len(self.tokens):
            return False
        token = self.tokens[self.index]
        return token.value in values and (token.operator or token.raw == token.value)

    def take(self, expected=None):
        if self.index == len(self.tokens) or (expected and not self.at(expected)):
            raise ValueError(f"unsupported shell syntax; expected {expected or 'a word'}")
        token = self.tokens[self.index]
        self.index += 1
        return token

    def sequence(self, *stops):
        result = []
        while self.index < len(self.tokens) and not self.at(*stops):
            terms, ops = [self.pipeline()], []
            while self.at("&&", "||"):
                ops.append(self.take().value)
                terms.append(self.pipeline())
            result.append(Node("chain", children=terms, ops=ops))
            if self.at(";"):
                self.take()
            elif self.index < len(self.tokens) and not self.at(*stops):
                raise ValueError(f"unsupported shell separator: {self.take().value}")
        return result

    def pipeline(self):
        commands = [self.command()]
        while self.at("|"):
            self.take()
            commands.append(self.command())
        return Node("pipeline", children=commands)

    def command(self):
        if self.at("if"):
            return self.conditional()
        if self.at("case"):
            return self.case()
        if self.at("{", "("):
            closing = "}" if self.take().value == "{" else ")"
            body = self.sequence(closing)
            self.take(closing)
            return Node("group", children=body)
        words = []
        while self.index < len(self.tokens) and not self.at(";", "&&", "||", "|", ";;", "(", ")", "&"):
            words.append(self.take())
        if not words:
            raise ValueError("empty or unsupported shell command")
        return Node("simple", words=words)

    def conditional(self):
        self.take("if")
        branches = []
        while True:
            condition = self.sequence("then")
            self.take("then")
            body = self.sequence("elif", "else", "fi")
            branches.append(Node("branch", children=[condition, body]))
            if not self.at("elif"):
                break
            self.take()
        if self.at("else"):
            self.take()
            branches.append(Node("branch", children=[[], self.sequence("fi")]))
        self.take("fi")
        return Node("if", children=branches)

    def case(self):
        self.take("case")
        self.take()
        self.take("in")
        branches = []
        while not self.at("esac"):
            while not self.at(")"):
                self.take()
            self.take(")")
            branches.append(self.sequence(";;", "esac"))
            if self.at(";;"):
                self.take()
        self.take("esac")
        return Node("case", children=branches)


PARAMETER = re.compile(r"\$(?:([A-Za-z_]\w*)|\{([A-Za-z_]\w*)\})")
SHA256_FIELD = "[0123456789abcdefABCDEF]{64}"
PACKAGES = {"apt-get", "apt", "apk", "dnf", "yum", "microdnf", "npm", "pnpm", "pip", "pip3"}
# Shell builtins/wrappers outside this subset can change the parent's options,
# interpret generated code, or mutate variables without an assignment command.
COMMANDS = PACKAGES | {
    "curl", "set", "echo", "printf", "test", "[", "grep", "head", "dpkg", "mkdir", "tar", "rm",
    "chmod", "install", "cp", "gpg", "unzip", "ln", "cat", "true", "false", "exit", "sh", "sha256sum",
}


def command_words(words):
    index = 0
    while index < len(words) and re.match(r"^[A-Za-z_]\w*=", words[index].raw):
        index += 1
    return words[index:]


def invocation(words):
    return [word.value for word in command_words(words)]


def plain_word(word, variables=False):
    quote, index = "", 0
    while index < len(word.raw):
        char = word.raw[index]
        if char == "\\" and quote != "'":
            index += 2
            continue
        if char == quote:
            quote = ""
        elif char in "\"'" and not quote:
            quote = char
        elif char == "$" and quote != "'":
            match = PARAMETER.match(word.raw, index)
            if not variables or not match:
                raise ValueError("unsupported expansion or command substitution; use literal commands and quoted plain URL variables")
            if quote != '"':
                raise ValueError("unquoted URL expansion can add curl arguments; double-quote plain variables")
            index = match.end()
            continue
        elif not quote and char in "*?[":
            raise ValueError("unsupported unquoted glob in curl argument or command")
        index += 1


def url_prefix(value, variables):
    literal = PARAMETER.sub("", value)
    if re.search(r"[\s;&|<>()`\\{}\[\]]", literal):
        return False
    if re.match(r"^(?:https?|file)://", value):
        return True
    match = PARAMETER.match(value)
    return bool(match and (match[1] or match[2]) in variables)


def is_curl(words):
    args = invocation(words)
    return bool(args and args[0] == "curl")


def literal_path(value):
    if not re.fullmatch(r"[A-Za-z0-9_./+-]+", value) or value == "-":
        raise ValueError(f"unsupported download filename {value!r}; use a literal file path")
    path = posixpath.normpath(value)
    if path in {".", ".."} or path.startswith(("/dev/", "/proc/", "/sys/")):
        raise ValueError(f"unsupported download filename {value!r}; use a regular artifact file")
    return path


def curl_output(words, variables):
    if words[0].value != "curl":
        raise ValueError("unsupported curl wrapper; invoke curl directly")
    for word in words[1:]:
        plain_word(word, variables=True)
    args = [word.value for word in words[1:]]
    output, remote, urls, end_options = None, False, [], False
    while args:
        arg = args.pop(0)
        if arg == "--":
            end_options = True
            urls.extend(args)
            break
        elif arg in {"-o", "--output"}:
            if output is not None or not args:
                raise ValueError("unsupported curl outputs; use one URL and one file per command")
            output = args.pop(0)
        elif arg.startswith("--output=") or (arg.startswith("-o") and len(arg) > 2):
            if output is not None:
                raise ValueError("multiple curl outputs are unsupported")
            output = arg.split("=", 1)[1] if arg.startswith("--") else arg[2:]
        elif re.fullmatch(r"-[fsSLO]*o.*", arg):
            if output is not None:
                raise ValueError("multiple curl outputs are unsupported")
            flags, attached = arg[1:].split("o", 1)
            remote |= "O" in flags
            if not attached and not args:
                raise ValueError("curl -o needs an output filename")
            output = attached or args.pop(0)
        elif arg == "--remote-name" or re.fullmatch(r"-[fsSLO]+", arg):
            remote |= arg == "--remote-name" or "O" in arg
        elif arg in {"--fail", "--silent", "--show-error", "--location", "--retry-all-errors"}:
            pass
        elif arg in {"--retry", "--retry-delay", "--retry-max-time", "--connect-timeout"}:
            if not args or not re.fullmatch(r"[0-9]+", args.pop(0)):
                raise ValueError(f"curl {arg} needs a literal number")
        elif arg.startswith("-"):
            raise ValueError(f"unsupported curl option {arg!r}")
        else:
            urls.append(arg)
    if len(urls) != 1 or (output is not None and remote):
        raise ValueError("unsupported curl form; use one URL and one explicit output")
    if remote:
        if PARAMETER.search(urls[0]):
            raise ValueError("remote-name needs a literal URL to prove a literal file path; use -o for URL variables")
        output = urls[0].rsplit("/", 1)[-1]
    if output is None:
        raise ValueError("curl stdout/direct consumption is unverified; download to a checked file")
    path = literal_path(output)
    if not end_options and not url_prefix(urls[0], variables):
        raise ValueError("unsupported URL prefix; put -- before the quoted URL or assign a literal protocol prefix")
    return path


def checksum_file(commands):
    if len(commands) != 2 or any(command.kind != "simple" for command in commands):
        return None
    producer, consumer = ([word.value for word in command.words] for command in commands)
    if not consumer or consumer[0] != "sha256sum":
        return None
    options = consumer[1:]
    if options and options[0] == "--strict":
        options = options[1:]
    if options not in (["-c", "-"], ["--check", "-"]):
        raise ValueError("unsupported checksum options; use sha256sum -c -")
    if len(producer) == 2 and producer[0] == "echo":
        data = producer[1]
    elif len(producer) == 3 and producer[:2] == ["printf", "%s\\n"]:
        data = producer[2]
    else:
        raise ValueError("unsupported checksum input; pipe echo 'HASH  FILE' or printf '%s\\n' into sha256sum -c -")
    match = re.fullmatch(r"([a-fA-F0-9]{64}|\$[A-Za-z_]\w*|\$\{[A-Za-z_]\w*\}) +\*?([^\s]+)", data)
    if not match:
        raise ValueError("checksum must name one hash and the downloaded file")
    if PARAMETER.fullmatch(match[1]) and commands[0].words[-1].raw != f'"{data}"':
        raise ValueError("checksum variable must be double-quoted with the literal filename")
    return literal_path(match[2]), match[1]


def hash_validation(commands):
    if len(commands) != 2 or any(command.kind != "simple" for command in commands):
        return None
    producer, consumer = ([word.value for word in command.words] for command in commands)
    # NUL-delimited whole-record matching rejects embedded/trailing newlines too.
    if consumer != ["grep", "-zExq", SHA256_FIELD] or len(producer) != 3 or producer[:2] != ["printf", "%s"]:
        return None
    match = PARAMETER.fullmatch(producer[2])
    if not match or commands[0].words[2].raw != f'"{producer[2]}"':
        raise ValueError("hash validation requires one double-quoted variable")
    plain_word(commands[1].words[2])
    return match[1] or match[2]


class Checker:
    def __init__(self, tree):
        self.pending = set()
        self.urls = set()
        self.hashes = set()
        self.errexit = False
        self.first = tree[0].children[0].children[0] if tree else None
        if self.first and self.first.kind == "simple" and len(tree[0].children[0].children) == 1:
            args = [word.value for word in self.first.words]
            self.errexit = args in (["set", "-e"], ["set", "-eu"], ["set", "-ue"], ["set", "-eux"], ["set", "-o", "errexit"])

    def boundary(self):
        if self.pending:
            raise ValueError(f"curl download(s) {', '.join(sorted(self.pending))} need a same-file checksum before another command or branch")

    def sequence(self, tree, root=False, condition=False):
        for index, chain in enumerate(tree):
            protected = False
            if chain.ops:
                # An earlier && failure can skip the entire tail with errexit disabled.
                protected = root and index == len(tree) - 1 and all(op == "&&" for op in chain.ops)
            for pipeline in chain.children:
                contains_curl = any(command.kind == "simple" and is_curl(command.words) for command in pipeline.children)
                checked = checksum_file(pipeline.children)
                validated = hash_validation(pipeline.children)
                if contains_curl or checked or validated:
                    if condition or (chain.ops and not protected) or (not chain.ops and not self.errexit):
                        raise ValueError("download/checksum must fail closed: initial set -e with unconditional commands, or a terminal && chain")
                if contains_curl:
                    if len(pipeline.children) != 1:
                        raise ValueError("curl in a pipeline is unsupported; checksum the file before consumption")
                    path = curl_output(pipeline.children[0].words, self.urls)
                    if path in self.pending:
                        raise ValueError(f"{path} is overwritten before its checksum")
                    self.pending.add(path)
                elif checked:
                    path, expected = checked
                    variable = PARAMETER.fullmatch(expected)
                    if variable and (variable[1] or variable[2]) not in self.hashes:
                        raise ValueError("checksum variable needs a literal 64-hex assignment or fail-closed hash validation before the download")
                    if path not in self.pending:
                        raise ValueError(f"checksum for {path} does not match a pending curl download")
                    self.pending.remove(path)
                elif validated:
                    self.boundary()
                    self.hashes.add(validated)
                else:
                    self.boundary()
                    for command in pipeline.children:
                        self.command(command, condition or bool(chain.ops) or len(pipeline.children) != 1)
        self.boundary()

    def command(self, node, condition):
        if node.kind == "simple":
            args = invocation(node.words)
            if not args:
                for word in node.words:
                    name, value = word.value.split("=", 1)
                    if url_prefix(value, self.urls):
                        if not condition:
                            self.urls.add(name)
                    else:
                        self.urls.discard(name)
                    if re.fullmatch(SHA256_FIELD, value):
                        if not condition:
                            self.hashes.add(name)
                    else:
                        self.hashes.discard(name)
                return
            if args[0] == "set" and node is self.first and self.errexit:
                return
            if args[0] in {"set", "trap", "eval", "alias", "source", ".", "exec", "for", "while", "until", "select", "function", "!", "time"}:
                raise ValueError(f"unsupported {args[0]} in a curl RUN; keep download/check commands explicit")
        elif node.kind == "if":
            before, outcomes = self.urls.copy(), []
            hashes_before, hash_outcomes = self.hashes.copy(), []
            for branch in node.children:
                self.urls = before.copy()
                self.hashes = hashes_before.copy()
                self.sequence(branch.children[0], condition=True)
                self.sequence(branch.children[1], condition=condition)
                outcomes.append(self.urls)
                hash_outcomes.append(self.hashes)
            self.urls = before.intersection(*outcomes)
            self.hashes = hashes_before.intersection(*hash_outcomes)
        elif node.kind == "case":
            before, outcomes = self.urls.copy(), []
            hashes_before, hash_outcomes = self.hashes.copy(), []
            for branch in node.children:
                self.urls = before.copy()
                self.hashes = hashes_before.copy()
                self.sequence(branch, condition=condition)
                outcomes.append(self.urls)
                hash_outcomes.append(self.hashes)
            self.urls = before.intersection(*outcomes)
            self.hashes = hashes_before.intersection(*hash_outcomes)
        else:
            self.sequence(node.children, condition=True)


def inspect_commands(node, piped=False):
    if isinstance(node, list):
        return any([inspect_commands(child, piped) for child in node])
    if node.kind == "simple":
        words = command_words(node.words)
        for word in node.words[:len(node.words) - len(words)]:
            if re.search(r"\bcurl\b", word.value) and not url_prefix(word.value.split("=", 1)[1], set()):
                raise ValueError("unsupported curl wrapper/generated command text in assignment")
        if not words:
            return False
        try:
            if words[0].raw != "[":
                plain_word(words[0])
        except ValueError as error:
            raise ValueError("unsupported curl wrapper or dynamic command name") from error
        name = words[0].value
        if not re.fullmatch(r"[A-Za-z0-9_./+-]+|\[", name):
            raise ValueError("unsupported curl wrapper or dynamic command name")
        if name == "curl":
            if piped:
                raise ValueError("fail closed: curl in a pipeline is unsupported; checksum the file before consumption")
            return True
        if name not in COMMANDS and not name.startswith("/"):
            raise ValueError(f"unsupported {name} command or curl wrapper; use explicit supported commands")
        if name in {"echo", "printf"}:
            if name == "printf" and len(words) > 1 and words[1].value.startswith("-"):
                raise ValueError("unsupported printf options in a curl RUN; emit literal data only")
            if piped:
                raise ValueError("generated command text in a pipeline is unsupported")
            for index, word in enumerate(words):
                if word.operator and (word.value != ">&" or index + 1 == len(words) or words[index + 1].value != "2"):
                    raise ValueError("generated command text with redirection is unsupported; only stderr diagnostics are supported")
        references = [word for word in words[1:] if re.search(r"\bcurl\b", word.value)]
        if not references and posixpath.basename(name) != "curl":
            return False
        if name in {"echo", "printf"}:
            return False
        if name in PACKAGES and any(word.value in {"install", "add"} for word in words[1:]):
            if all(re.fullmatch(r"curl(?:=[A-Za-z0-9.+:~-]+)?", word.value) for word in references):
                return False
        raise ValueError("fail closed: unsupported curl wrapper or generated shell command")
    if node.kind == "pipeline":
        if checksum_file(node.children) or hash_validation(node.children):
            return False
        piped |= len(node.children) > 1
    # Do not short-circuit: unsupported commands after a valid curl still matter.
    return any([inspect_commands(child, piped) for child in node.children])


def check_run(body):
    if body.startswith("--"):
        raise ValueError("unsupported RUN option with curl; keep the checked download in an explicit shell RUN")
    if body.startswith("["):
        raise ValueError("exec-form curl RUN is unsupported; use a shell RUN with an explicit checksum")
    tokens = tokenize(body)
    for token in tokens:
        if "$(" in token.raw and re.search(r"\bcurl\b", token.value):
            raise ValueError("curl in command substitution is unverified; download to a checked file")
        if "$((" in token.raw or re.search(r"\$\{[A-Za-z_]\w*:?=", token.raw):
            raise ValueError("unsupported mutating expansion in a curl RUN")
    parser = Parser(tokens)
    tree = parser.sequence()
    if inspect_commands(tree):
        Checker(tree).sequence(tree, root=True)


# wget is supported in one shape only: a signing key fetched to a literal file in an
# errexit RUN, whose fingerprint that RUN asserts against a literal 40-hex value before
# the file is used for anything else. An ADD of a URL needs --checksum. Anything else
# is a download nobody checks, trusted on first fetch.
FINGERPRINT_ASSERT = r'\[ "\$\{?fpr\}?" = "[0-9A-F]{40}" \] \|\| \{[^}]*exit 1; \}'


def key_check(path):
    """The one key-fetch sequence the guard accepts, as a regex anchored at its first step: show path's keys,
    require exactly one primary key, take that key's fingerprint from the same output, then assert it. Two keys in
    one file would both be trusted by gpg --dearmor while awk reads only the first, so the count is part of it."""
    sep = r";\s*"
    return (re.escape(f'keys="$(gpg --show-keys --with-colons {path})"') + sep
            + re.escape("[ \"$(printf '%s\\n' \"$keys\" | grep -c '^pub:')\" = 1 ] || {") + r"[^}]*exit 1; \}" + sep
            + re.escape("fpr=\"$(printf '%s\\n' \"$keys\" | awk -F: '$1 == \"fpr\" { print $10; exit }')\"") + sep
            + FINGERPRINT_ASSERT)


def executed(body):
    """body up to its shell comment: the part tokenize reads, so a check sequence in a comment is not counted."""
    index = 0
    while index < len(body):
        operator = re.match(r"&&|\|\||;;|>>|<<|>&|<&|[;&|()<>]", body[index:])
        if body[index].isspace():
            index += 1
        elif body[index] == "#":
            return body[:index]
        elif operator:
            index += len(operator[0])
        else:
            index = word_end(body, index)
    return body


def wget_key_file(words):
    for word in words[1:]:
        plain_word(word)
    args = [word.value for word in words[1:]]
    output, urls = None, []
    while args:
        arg = args.pop(0)
        if arg in {"-O", "-qO"} and args and output is None:
            output = args.pop(0)
        elif arg in {"-q", "--quiet"}:
            pass
        elif arg.startswith("-"):
            raise ValueError(f"unsupported wget option {arg!r}; use wget -qO <file> <https URL>")
        else:
            urls.append(arg)
    if output in (None, "-") or len(urls) != 1 or not urls[0].startswith("https://"):
        raise ValueError("wget stdout/direct consumption is unverified; use wget -qO <file> <https URL> and assert the key's fingerprint")
    return literal_path(output)


def wget_downloads(node, piped=False):
    if isinstance(node, list):
        return [fetch for child in node for fetch in wget_downloads(child, piped)]
    if node.kind == "simple":
        words = command_words(node.words)
        if not any(re.search(r"\bwget\b", word.value) for word in node.words):
            return []
        name = words[0].value if words else ""
        if name == "wget":
            if piped:
                raise ValueError("wget in a pipeline is unverified; download to a file and assert its fingerprint")
            return [(wget_key_file(words), words[0])]
        references = [word.value for word in words[1:] if re.search(r"\bwget\b", word.value)]
        if name in PACKAGES and references == ["wget"] * len(references):
            return []
        if name == "command" and [word.value for word in words[1:3]] == ["-v", "wget"] and references == ["wget"]:
            return []
        raise ValueError("fail closed: unsupported wget wrapper or generated shell command")
    if node.kind == "pipeline":
        piped |= len(node.children) > 1
    return wget_downloads(node.children, piped)


def check_wget(body):
    tokens = tokenize(body)
    for token in tokens:
        if ("$(" in token.raw or "`" in token.raw) and re.search(r"\bwget\b", token.value):
            raise ValueError("wget in command substitution is unverified; download to a checked file")
    tree = Parser(tokens).sequence()
    fetches = wget_downloads(tree)
    paths = [path for path, _ in fetches]
    order = {id(token): index for index, token in enumerate(tokens)}
    # The RUN's own commands: a chain of one command, under no &&, ||, if, case or group.
    own = [chain.children[0].children[0] for chain in tree if not chain.ops and len(chain.children[0].children) == 1]
    body = executed(body)
    if paths and not re.match(r"set -e(u|o errexit)?;", body):
        raise ValueError("a wget key fetch must fail closed: start the RUN with set -eu")
    for path, fetch in fetches:
        if paths.count(path) != 1:
            raise ValueError(f"wget download {path} is fetched more than once in one RUN; fetch each key file once, then assert it before use")
        show = f'keys="$(gpg --show-keys --with-colons {path})"'
        at = body.find(show)
        check = re.compile(key_check(path)).match(body, at) if at >= 0 else None
        if not check:
            raise ValueError(f"wget download {path} needs its key fingerprint asserted as one sequence: {show}; "
                             "[ \"$(printf '%s\\n' \"$keys\" | grep -c '^pub:')\" = 1 ] || { ...; exit 1; }; "
                             "fpr=\"$(printf '%s\\n' \"$keys\" | awk -F: '$1 == \"fpr\" { print $10; exit }')\"; "
                             "[ \"$fpr\" = \"<40 hex>\" ] || { ...; exit 1; }")
        shown = next((node.words[0] for node in own if node.kind == "simple" and node.words[0].raw == show), None)
        if shown is None:
            raise ValueError(f"wget download {path} needs its fingerprint assert among the RUN's own commands, not under &&, ||, if, case or a group")
        if order[id(fetch)] > order[id(shown)]:
            raise ValueError(f"wget download {path} is fetched after its fingerprint is asserted; fetch it, then assert it, then use it")
        if body[:check.end()].count(path) != 2:
            raise ValueError(f"wget download {path} is used before its fingerprint is asserted")


# A package an image takes from the npm registry is downloaded with `npm pack`, checked against a
# sha256 this tree records, then installed (or unpacked) from that file, offline and without its
# install scripts. A version alone names whatever the registry serves for it.
HASH_LITERAL = re.compile(SHA256_FIELD)
CLAUDE_BY_VERSION = "@anthropic-ai/claude-code@$CLAUDE_CODE_VERSION"
CONTROL_WORDS = {"if", "then", "elif", "else", "do", "{", "!"}


def shell_commands(tokens):
    """Each simple command as its words, with the offset of its first token; control words are dropped."""
    command, start = [], 0
    for index, token in enumerate([*tokens, Token(";", True)]):
        if not token.operator:
            if not command:
                start = index
            command.append(token.value)
            continue
        while command and command[0] in CONTROL_WORDS:
            command = command[1:]
        if command:
            yield start, command
        command = []


def npm_by_name(words):
    """words with a path to npm, pnpm or npx that has arguments after it cut to the program's name."""
    if words[0] == "install":  # the coreutils one: its paths are files
        return words
    return [re.sub(r"^.*/(p?npm|npx)$", r"\1", word) for word in words[:-1]] + words[-1:]


def check_npm(body, args):
    tokens = tokenize(body)
    for token in tokens:
        if re.search(r"\bp?npm\s+(\S+\s+)*(install|i|add|pack|fetch|exec)\b|\bnpx\s", token.value):
            raise ValueError("a package install inside a quoted command or substitution is unverified; run it as its own command")
    commands = [(at, npm_by_name(words)) for at, words in shell_commands(tokens) if words[0] not in {"echo", "printf"}]
    npm = [(at, words[words.index("npm") + 1:]) for at, words in commands if "npm" in words]
    for _, words in commands:
        if "npx" in words or ("npm" in words and "exec" in words):
            raise ValueError("npx runs an unchecked download; npm pack it, check its sha256, then install the file")
        if "pnpm" in words and {"install", "i", "add", "fetch"} & set(words):
            missing = {"--frozen-lockfile", "--ignore-scripts"} - set(words)
            if missing:
                raise ValueError(f"pnpm in an image build needs {' and '.join(sorted(missing))}")
    if not npm:
        return
    # `NAME=value` in this RUN and `ARG NAME=value` above it: a check's variable must be able to hold a recorded hash.
    values = {}
    for name, value in [*args, *re.findall(r"(?:^|[\s;)])([A-Za-z_]\w*)=\"?([^\s;\"]*)", body)]:
        values.setdefault(name, []).append(value)
    checked = {}
    packs = [at for at, words in npm if words[:1] == ["pack"]]
    fail_closed = bool(re.match(r"set -eu?;", body))
    for index, token in enumerate(tokens):
        if [other.value for other in tokens[index + 2:index + 7]] != ["|", "sha256sum", "--strict", "-c", "-"] or token.value != "echo":
            continue
        match = re.fullmatch(r"(?:([0-9a-f]{64})|\$(\w+))  (/tmp/\S+\.tgz)", tokens[index + 1].value)
        after = tokens[index + 7].value if index + 7 < len(tokens) else ""
        if not match or after not in ({"&&", ";"} if fail_closed else {"&&"}):
            continue
        sources = values.get(match[2], [])
        sources = sources + [value for source in sources if source.startswith("$") for value in values.get(source[1:], [])]
        if match[1] or any(HASH_LITERAL.fullmatch(value) for value in sources):
            checked[match[3]] = index
    for at, words in commands:
        installs = "npm" in words and bool({"install", "i", "add"} & set(words))
        if not installs and words[0] != "tar":
            continue
        for path in [word for word in words if word.endswith(".tgz")]:
            if path not in checked or not checked[path] < at or any(checked[path] < pack for pack in packs):
                raise ValueError(f"{path} is used without a sha256 check after its npm pack: echo \"<hash>  {path}\" | sha256sum --strict -c -")
        if not installs:
            continue
        specs = [word for word in words[words.index("npm") + 2:] if not word.startswith("-")]
        if specs and all(spec.startswith("/tmp/") and spec.endswith(".tgz") for spec in specs):
            if not {"--offline", "--ignore-scripts"} <= set(words):
                raise ValueError("npm install of a checked tarball needs --offline and --ignore-scripts")
            continue
        pin = next((value for name, value in args if name == "CLAUDE_CODE_VERSION"), "")
        if specs == [CLAUDE_BY_VERSION] and pin and all(
                re.search(rf"{re.escape(pin)}/{plat}\) plat_sum=[0-9a-f]{{64}};;", body) for plat in ("linux-x64", "linux-arm64")):
            continue  # the documented channel override; the version this tree pins takes the checked branch
        raise ValueError(f"npm install {' '.join(specs)} is not checked against a hash; npm pack it, check its sha256, then install the file")


def check_file(path):
    with open(path, encoding="utf-8", newline="") as handle:
        text = handle.read().removeprefix("\ufeff")
    custom_shell = False
    if ESCAPE_DIRECTIVE.search(text):
        raise ValueError(f"{path}: custom SHELL/escape parser directive is unsupported; use the default escape character")
    try:
        parsed = list(instructions(text))
    except ValueError as error:
        raise ValueError(f"{path}: {error}") from error
    args = []
    for number, name, body in parsed:
        if name == "ARG" and "=" in body:
            args.append(tuple(body.split("=", 1)))
        if name == "ONBUILD":
            name, body = (body.split(None, 1) + ["", ""])[:2]
            name = name.upper()
        if name == "SHELL":
            custom_shell = True
        if name == "ADD" and re.search(r"(^|\s)(https?|git)://", body) and not re.search(r"--checksum=sha256:[0-9a-f]{64}\s", body):
            raise ValueError(f"{path}:{number}: ADD of a URL needs --checksum=sha256:<hash>")
        if name != "RUN":
            continue
        try:
            if "<<" in body:
                raise ValueError("heredoc RUN is unsupported; use explicit continued RUN commands")
            candidate = body + "\n" + PARAMETER.sub("", body)
            candidate = candidate.replace("\\", "").replace("'", "").replace('"', "")
            if re.search(r"\bwget\b", candidate):
                if custom_shell:
                    raise ValueError("custom SHELL/escape with wget is unsupported")
                check_wget(body)
            if re.search(r"\bcurl\b", candidate):
                if custom_shell:
                    raise ValueError("custom SHELL/escape with curl is unsupported")
                if ODD_WHITESPACE.search(body):
                    raise ValueError("form feed, vertical tab or Unicode line/space characters in a curl RUN are unsupported")
                check_run(body)
            if re.search(r"\b(npm|npx|pnpm)\b", candidate):
                check_npm(body, args)
        except (ValueError, IndexError) as error:
            raise ValueError(f"{path}:{number}: {error}") from error


if __name__ == "__main__":
    failed = False
    for filename in sys.argv[1:]:
        try:
            check_file(filename)
        except ValueError as error:
            print(f"FAIL: {error}", file=sys.stderr)
            failed = True
    sys.exit(int(failed))
