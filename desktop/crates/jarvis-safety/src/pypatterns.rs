//! Hard-deny shell and Windows command patterns ported from Freefall (`pypatterns.rs`)
//! with possessive whitespace quantifiers and bypass hardenings from Freefall PRs
//! #3608, #1515, #1524, #1354, and #1301.

/// Invisible formatting and combining characters stripped during Windows deny checks.
pub const INVISIBLE_MARKS: &str = r"\u{00ad}\u{034f}\u{061c}\u{115f}\u{1160}\u{17b4}\u{17b5}\u{180b}-\u{180f}\u{200b}-\u{200f}\u{202a}-\u{202e}\u{2060}-\u{206f}\u{3164}\u{fe00}-\u{fe0f}\u{feff}\u{ffa0}\u{0300}-\u{036f}\u{1ab0}-\u{1aff}\u{1dc0}-\u{1dff}\u{20d0}-\u{20ff}\u{fe20}-\u{fe2f}";

/// POSIX/Unix shell hard-deny pattern (`(?im)`).
///
/// Includes:
/// - Possessive whitespace quantifiers (`\s++`, `\s*+`) for linear-time failure (PR #3608).
/// - Disk-wipe tools (`mke2fs`, `mkdosfs`, `mkntfs`, `mkswap`, `blkdiscard`,
///   `wipefs -a/--all`, and `diskutil` wipe verbs) from Freefall PR #1301.
/// - `eval` of base64-decoded command substitution from Freefall PR #1354.
pub const DENY_TEXT: &str = r###"(?im)(rm\s+-[a-z]*r[a-z]*f|rm\s+-[a-z]*f[a-z]*r|\bsudo\b|\bmkfs\b|\b(?:mke2fs|mkdosfs|mkntfs|mkswap|blkdiscard)\b|\bwipefs\b(?=[^;&|\r\n]*\s(?:-[a-z]*a|--all\b))|\bdd\s+if=|:\(\)\s*\{|(?:^|[;&|(`\s/])(?<!\bgit[ \t])(?<!\bgit[ \t]{2})rm\s++(?:-[a-qs-z]*+\s++|--(?!recursive\b)[a-z-]*+\s++)*+(?:-[a-z]*r[a-z]*\b|--recursive\b|(?:[^\s;&|'"`/]*+/)*+\*(?=[\s;&|)`]|$))|\b(?:curl|wget)\b(?:(?!\b(?:curl|wget)\b)[^\r\n])*?(?:(?<!\|)(?<!\|\s)\|(?!\|)&?|>\()\s*+(?:[({]\s*+)*+(?:(?:(?:[^\s|;&()<>`]*/)?(?:env|command|exec|nohup|xargs|busybox|nice|setsid|time|stdbuf|timeout|sudo|doas|caffeinate|unbuffer|arch|ionice|chrt|flock|parallel|taskset|unshare)\b[^|;&()\r\n]*?\s)?(?:(?:[^\s|;&()<>`]*/)?(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b|["']?\$\{?SHELL\b|(?:source|\.)\s++(?:/dev/stdin|/dev/fd/0|/proc/self/fd/0|-)(?=\s|$|[;&|)])|"[^"\r\n]*/(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b"|'[^'\r\n]*/(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b'|(?:`|\$\()[^`)|;&\r\n]*?\b(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b)|(?:(?:[^\s|;&()<>`]*/)?(?:env|command|exec|nohup|xargs|busybox|nice|setsid|time|stdbuf|timeout|sudo|doas|caffeinate|unbuffer|arch|ionice|chrt|flock|parallel|taskset|unshare)\b(?:\s++(?:-[^\s]++|[0-9.]++|(?!-)[^\s/|;&()]*+/[^\s]*+))*\s++)?(?:[^\s|;&()<>`]*/)?[\w.-]*+(?:[?*]|\[[^\]\s/]++\])[\w.?*\[\]-]*+(?=\s|$|[;&|)]))|\b(?:curl|wget)\b\s++[^|\s](?:(?!\b(?:curl|wget)\b)[^\r\n])*?(?:(?<!\|)(?<!\|\s)\|(?!\|)&?|>\()\s*+(?:[({]\s*+)*+(?:(?:[^\s|;&()<>`]*/)?(?:env|command|exec|nohup|xargs|busybox|nice|setsid|time|stdbuf|timeout|sudo|doas|caffeinate|unbuffer|arch|ionice|chrt|flock|parallel|taskset|unshare)\b[^|;&()\r\n]*?\s)?(?:[^\s|;&()<>`]*/)?(?:(?:python[0-9.]*|perl[0-9.]*|ruby|node(?:js)?|php[0-9.]*|osascript)\b(?:\s++(?:-(?![a-z0-9]*[cemrp])[a-z0-9]++|--(?!eval|print|command)[\w-]++))*+(?:(?:\s++--)?\s++(?:-|/dev/stdin|/dev/fd/0|/proc/self/fd/0)(?=\s|$|[;&|)])|(?=\s*+(?:[;&|)#\r\n]|[0-9]*+>(?!=)|$)))|(?:pwsh|powershell)(?:\.exe)?\b(?:\s++-(?!(?:c|command|commandwithargs|cwa|e|ec|encodedcommand|f|file)\b)\w++(?:\s++(?!-)[^\s;&|()<>]++)?)*+(?:\s++(?:-(?:c|command|f|file)\s++)?(?:-|/dev/stdin|/dev/fd/0|/proc/self/fd/0)(?=\s|$|[;&|)])|(?=\s*+(?:[;&|)#\r\n]|[0-9]*+>(?!=)|$))))|(?<!-)\b(?:(?:python[0-9.]*|perl[0-9.]*|ruby|node(?:js)?|php[0-9.]*|osascript)\b|(?:pwsh|powershell)(?:\.exe)?\b)(?:\s++-[\w-]++)*+(?:\s++-(?=\s))?(?:\s*+(?:<<<|<)\s*+|\s++)["']?(?:(?:\$\(|<\(|(?<![\w\]])=\()|`)(?:(?!(?<!-)\b(?:(?:python[0-9.]*|perl[0-9.]*|ruby|node(?:js)?|php[0-9.]*|osascript)\b|(?:pwsh|powershell)(?:\.exe)?\b)(?:\s++-(?:(?!\b(?:curl|wget)\b)[\w-])++)*+(?:\s++-(?=\s))?(?:\s*+(?:<<<|<)\s*+|\s++)["']?(?:\$\(|<\(|(?<![\w\]])=\())[^)`])*?\b(?:curl|wget)\b|\beval\s++"?\$\s*\([^)]*\bbase64\b|\bdiskutil\s+(?:erase\w*|secureErase|zeroDisk|randomDisk|reformat|partitionDisk)\b|csrutil\s+disable|(?:^|[;&|(`{])[ \t]*+(?:[^\s;&|()<>`'"{]*/)?(?:shutdown(?:\s++(?:-[a-z]++|now\b|\+?[0-9]++\b|[0-9]{1,2}:[0-9]{2}\b)|(?=[ \t]*+(?:$|[;&|)#])))|(?:reboot|halt|poweroff)(?:\s++-|(?=[ \t]*+(?:$|[;&|)#])))|systemctl\s++(?:-[\w-]++\s++)*+(?:poweroff|reboot|halt|kexec|soft-reboot)\b|(?:tel)?init\s++[06]\b)|\b(?:chmod|chown|chgrp)\s++(?:(?!(?:chmod|chown|chgrp)\b)[^\s;&|]++\s++)*?(?:-[a-z]*r[a-z]*|--recursive)\s++(?:(?!(?:chmod|chown|chgrp)\b)[^\s;&|]++\s++)*?['"]?(?:/|~/?|\$\{?HOME\}?/?)\*?['"]?(?=[\s;&|)`]|$)|\bfind\s++(?:-[hlp]\s++)*+['"]?(?:/|~/?|\$\{?HOME\}?/?|/users/?|/home/?)['"]?(?=\s)(?:(?!\bfind\b)[^;&|\r\n])*?\s-(?:delete\b|exec(?:dir)?\s++(?:[^\s;&|]*/)?rm\b)|\bdd\b(?:(?!\bdd\b)[^;&|\r\n])*?\sof=['"]?/dev/(?!(?:null|zero|stdout|stderr|stdin|tty|fd/))|(?:\bbase64\s++(?:(?!base64\b|-[a-z]*d|--decode\b)[^\s|;&]++\s++)*+(?:-[a-z]*d[a-z]*|--decode)\b|\bxxd\s++(?:(?!xxd\b|-[a-z]*r)[^\s|;&]++\s++)*+-[a-z]*r|\bopenssl\s++(?:base64|enc)\b(?:(?!\bopenssl\b)[^|;&\r\n])*?\s-d\b|\buudecode\b)(?:(?!\b(?:base64|xxd|openssl|uudecode)\b)[^\r\n])*?(?:(?<!\|)(?<!\|\s)\|(?!\|)&?|>\()\s*+(?:(?:[({]\s*+)*+(?:(?:(?:[^\s|;&()<>`]*/)?(?:env|command|exec|nohup|xargs|busybox|nice|setsid|time|stdbuf|timeout|sudo|doas|caffeinate|unbuffer|arch|ionice|chrt|flock|parallel|taskset|unshare)\b[^|;&()\r\n]*?\s)?(?:(?:[^\s|;&()<>`]*/)?(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b|["']?\$\{?SHELL\b|(?:source|\.)\s++(?:/dev/stdin|/dev/fd/0|/proc/self/fd/0|-)(?=\s|$|[;&|)])|"[^"\r\n]*/(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b"|'[^'\r\n]*/(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b'|(?:`|\$\()[^`)|;&\r\n]*?\b(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b)|(?:(?:[^\s|;&()<>`]*/)?(?:env|command|exec|nohup|xargs|busybox|nice|setsid|time|stdbuf|timeout|sudo|doas|caffeinate|unbuffer|arch|ionice|chrt|flock|parallel|taskset|unshare)\b(?:\s++(?:-[^\s]++|[0-9.]++|(?!-)[^\s/|;&()]*+/[^\s]*+))*\s++)?(?:[^\s|;&()<>`]*/)?[\w.-]*+(?:[?*]|\[[^\]\s/]++\])[\w.?*\[\]-]*+(?=\s|$|[;&|)]))|(?:[({]\s*+)*+(?:(?:[^\s|;&()<>`]*/)?(?:env|command|exec|nohup|xargs|busybox|nice|setsid|time|stdbuf|timeout|sudo|doas|caffeinate|unbuffer|arch|ionice|chrt|flock|parallel|taskset|unshare)\b[^|;&()\r\n]*?\s)?(?:[^\s|;&()<>`]*/)?(?:(?:python[0-9.]*|perl[0-9.]*|ruby|node(?:js)?|php[0-9.]*|osascript)\b(?:\s++(?:-(?![a-z0-9]*[cemrp])[a-z0-9]++|--(?!eval|print|command)[\w-]++))*+(?:(?:\s++--)?\s++(?:-|/dev/stdin|/dev/fd/0|/proc/self/fd/0)(?=\s|$|[;&|)])|(?=\s*+(?:[;&|)#\r\n]|[0-9]*+>(?!=)|$)))|(?:pwsh|powershell)(?:\.exe)?\b(?:\s++-(?!(?:c|command|commandwithargs|cwa|e|ec|encodedcommand|f|file)\b)\w++(?:\s++(?!-)[^\s;&|()<>]++)?)*+(?:\s++(?:-(?:c|command|f|file)\s++)?(?:-|/dev/stdin|/dev/fd/0|/proc/self/fd/0)(?=\s|$|[;&|)])|(?=\s*+(?:[;&|)#\r\n]|[0-9]*+>(?!=)|$)))))|(?:\b(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b|\beval\b|\bsource\b|(?:^|(?<=[\s;&|(]))\.(?=\s))(?:(?!(?:(?:\$\(|<\(|(?<![\w\]])=\()|`)|(?:\b(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b|\beval\b|\bsource\b|(?:^|(?<=[\s;&|(]))\.(?=\s)))[^;&|\r\n]|(?:\$\(|<\(|(?<![\w\]])=\()(?:(?!(?:\b(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b|\beval\b|\bsource\b|(?:^|(?<=[\s;&|(]))\.(?=\s))(?:(?!(?:(?:\$\(|<\(|(?<![\w\]])=\()|`)|(?:\b(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b|\beval\b|\bsource\b|(?:^|(?<=[\s;&|(]))\.(?=\s)))[^;&|\r\n)])*+(?:\$\(|<\(|(?<![\w\]])=\())[^)])*+\)|`[^`]*+`)*?(?:(?:\$\(|<\(|(?<![\w\]])=\()|`)(?:(?!(?:\b(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b|\beval\b|\bsource\b|(?:^|(?<=[\s;&|(]))\.(?=\s))(?:(?!(?:(?:\$\(|<\(|(?<![\w\]])=\()|`)|(?:\b(?:(?:ba|z|da|k|a|c|tc|mk|ya)?sh|fish)\b|\beval\b|\bsource\b|(?:^|(?<=[\s;&|(]))\.(?=\s))|\b(?:curl|wget)\b|(?:\bbase64\s++(?:(?!base64\b|-[a-z]*d|--decode\b)[^\s|;&]++\s++)*+(?:-[a-z]*d[a-z]*|--decode)\b|\bxxd\s++(?:(?!xxd\b|-[a-z]*r)[^\s|;&]++\s++)*+-[a-z]*r|\bopenssl\s++(?:base64|enc)\b(?:(?!\bopenssl\b)[^|;&\r\n])*?\s-d\b|\buudecode\b))[^;&|\r\n)])*+(?:\$\(|<\(|(?<![\w\]])=\())[^)`])*?(?:\b(?:curl|wget)\b|(?:\bbase64\s++(?:(?!base64\b|-[a-z]*d|--decode\b)[^\s|;&]++\s++)*+(?:-[a-z]*d[a-z]*|--decode)\b|\bxxd\s++(?:(?!xxd\b|-[a-z]*r)[^\s|;&]++\s++)*+-[a-z]*r|\bopenssl\s++(?:base64|enc)\b(?:(?!\bopenssl\b)[^|;&\r\n])*?\s-d\b|\buudecode\b))|(?:^|[;&|({]|\b(?:then|do|else|exec|command)\s)\s*+["']?\$\(\s*+(?:[^\s;&|()<>`]*/)?(?:curl|wget)\b|^(?=[^\r\n]*\.ssh/(?:id_[a-z0-9_]++(?!\.pub)|[\w.-]*_key(?![\w.-])|identity(?![\w.-])|\*))(?=[^\r\n]*(?:\b(?:nc|ncat|netcat|socat|telnet|curl|wget)\b|/dev/(?:tcp|udp)/))[^\r\n])"###;

/// Windows cmd/PowerShell hard-deny pattern (`(?ix)`).
///
/// Includes PowerShell content-wipe cmdlets (`clear-content`, `clear-item`,
/// `clc`, `cli`, `set-content`) and PowerShell variable-assignment prefix
/// from Freefall PR #1524.
pub const WINDOWS_DENY_TEXT: &str = r###"(?ix)(?:(?:^|[;&|({'\r\n"]|\$(?:\{[^\r\n{}]+\}|[\w:]+)\s*+=\s*+|(?:(?:\b(?:cmd|powershell|pwsh)(?:\.exe)?|%comspec%|\$env:comspec\b|\$\{env:comspec\})"?(?:(?:[\s'",@(]*+(?:-(?:ep|ex\w*+|w\w*+|v\w*+|o\w*+|if|inp\w*+|psc\w*+|config\w*+|custom\w*+|settings\w*+)\s++(?:"[^"\r\n]*+"|'[^'\r\n]*+'|[^\s;&|()<>"'/-][^\s;&|()<>"']*+)|[/-](?!(?:del|erase|rd|rmdir|deltree|diskpart|shutdown|taskkill|bcdedit|cipher|remove-item|ri|rm|clear-disk|initialize-disk|format-volume|remove-partition|remove-volume|stop-computer|restart-computer|stop-process|invoke-expression|iex|format|sc|reg|vssadmin|wmic|clear-content|clear-item|clc|cli|set-content)(?:\.exe|\.com)?\b)[\w:]++))++\s*+|(?:[\s'",@(]*+[/-][\w:]++)++\s++|\s++))|\)\s*+(?:do|else)\s++|\bif\s++(?:/i\s++)?(?:not\s++)?(?:(?:exist|defined|errorlevel|cmdextversion)\s++(?:"[^"\r\n]*+"|[^\s"=]++)|(?:"[^"\r\n]*+"|[^\s"=]++)(?:\s*+==\s*+|\s++(?:equ|neq|lss|leq|gtr|geq)\s++)(?:"[^"\r\n]*+"|[^\s"=]++))\s++)(?:\s|[\u{00ad}\u{034f}\u{061c}\u{115f}\u{1160}\u{17b4}\u{17b5}\u{180b}-\u{180f}\u{200b}-\u{200f}\u{202a}-\u{202e}\u{2060}-\u{206f}\u{3164}\u{fe00}-\u{fe0f}\u{feff}\u{ffa0}\u{0300}-\u{036f}\u{1ab0}-\u{1aff}\u{1dc0}-\u{1dff}\u{20d0}-\u{20ff}\u{fe20}-\u{fe2f}])*+(?:(?:start-process|saps|start)\b(?:\s++(?:[-/](?:verb|wi\w*+|wo\w*+|cr\w*+|red\w*+|d)\s++(?:"[^"\r\n]*+"|'[^'\r\n]*+'|[^\s;&|()<>"'/-][^\s]*+)|[-/][\w:]++|"[^"\r\n]*+"))*+\s++['"]?)?|(?:@|=\s*+|\b(?:do|call|else)\s++|\bif\s[^;&|\r\n]{0,256}?\s)(?:start-process|saps|start)\b(?:\s++(?:[-/](?:verb|wi\w*+|wo\w*+|cr\w*+|red\w*+|d)\s++(?:"[^"\r\n]*+"|'[^'\r\n]*+'|[^\s;&|()<>"'/-][^\s]*+)|[-/][\w:]++|"[^"\r\n]*+"))*+\s++['"]?)
        @?(?:(?:[a-z]:|\$env:\w++|\$\{env:\w++\})?[^\s;&|(){}<>'":]*[\\/])?
        (?:
            (?:del|erase|rd|rmdir|deltree|diskpart|shutdown|taskkill|bcdedit|cipher\s+/w|
               remove-item|ri|rm|clear-disk|initialize-disk|format-volume|remove-partition|
               remove-volume|stop-computer|restart-computer|stop-process|invoke-expression|iex|
               clear-content|clear-item|clc|cli|set-content)
               (?:\.exe)?(?=[\s/;"']|$)
          | (?:invoke-expression|iex)\s*+\(
          | \[scriptblock\]::create\s*+\(
          | format(?:\.com|\.exe)?\s+(?:[a-z]:|/)
          | sc(?:\.exe)?\s+delete\b
          | reg(?:\.exe)?\s+(?:delete|import|restore)\b
          | vssadmin(?:\.exe)?\s+delete\b
          | wmic(?:\.exe)?\s++shadowcopy\b[^;&|\r\n]*?\bdelete\b
          | certutil(?:\.exe)?\s[^;&|\r\n]*?[-/]urlcache\b
          | bitsadmin(?:\.exe)?\s[^;&|\r\n]*?[-/]transfer\b
          | mshta(?:\.exe)?(?=[\s"']|$)
          | (?:[a-z]:(?:[^"\r\n\\/:]*+[\\/])*+)?(?:powershell|pwsh)(?:\.exe)?['"]?[\s'",@(]++(?:(?![-/–—―]['"]?e(?:c|n(?:c(?:o(?:d(?:ed?\w*+)?)?)?)?)?['"]?(?=[\s'",:]))[-/–—―](?:(?:ep|ex\w*+|w\w*+|v\w*+|o\w*+|if|inp\w*+|psc\w*+|config\w*+|custom\w*+|settings\w*+)\s++(?:"[^"\r\n]*+"|'[^'\r\n]*+'|[^\s;&|()<>"'/-][^\s;&|()<>"']*+)|[\w:]++)[\s'",@(]++)*+[-/–—―]['"]?e(?:c|n(?:c(?:o(?:d(?:ed?\w*+)?)?)?)?)?['"]?(?=[\s'",:])
          | (?:set|add)-mppreference\b[^;&|\r\n]*?\s[-–—―](?:exclusion\w*+|d(?!e[bf])\w*+(?!(?::|\s++)['"]?(?:\$false|false|0)['"]?(?=[\s;&|)]|$)))
        )
      | =\s*+(?:invoke-expression|iex)(?=[\s(])"###;

/// Windows start-anywhere deny pattern (`(?ix)`).
pub const WINDOWS_DENY_TEXT_ANYWHERE: &str = r###"(?ix)(?:^|[;&|({'\r\n"]|(?:(?:\b(?:cmd|powershell|pwsh)(?:\.exe)?|%comspec%|\$env:comspec\b|\$\{env:comspec\})"?(?:(?:[\s'",@(]*+(?:-(?:ep|ex\w*+|w\w*+|v\w*+|o\w*+|if|inp\w*+|psc\w*+|config\w*+|custom\w*+|settings\w*+)\s++(?:"[^"\r\n]*+"|'[^'\r\n]*+'|[^\s;&|()<>"'/-][^\s;&|()<>"']*+)|[/-](?!(?:del|erase|rd|rmdir|deltree|diskpart|shutdown|taskkill|bcdedit|cipher|remove-item|ri|rm|clear-disk|initialize-disk|format-volume|remove-partition|remove-volume|stop-computer|restart-computer|stop-process|invoke-expression|iex|format|sc|reg|vssadmin|wmic|clear-content|clear-item|clc|cli|set-content)(?:\.exe|\.com)?\b)[\w:]++))++\s*+|(?:[\s'",@(]*+[/-][\w:]++)++\s++|\s++))|\b(?:start-process|saps|start)(?:\s++-f\w*+)?\s++['"]?)\s*+
        @?(?:(?:[a-z]:|\$env:\w++|\$\{env:\w++\})?[^\s;&|(){}<>'":]*[\\/])?
        (?:
            (?:del|erase|rd|rmdir|deltree|diskpart|shutdown|taskkill|bcdedit|cipher\s+/w|
               remove-item|ri|rm|clear-disk|initialize-disk|format-volume|remove-partition|
               remove-volume|stop-computer|restart-computer|stop-process|invoke-expression|iex|
               clear-content|clear-item|clc|cli|set-content)
               (?:\.exe)?(?=[\s/;"']|$)
          | (?:invoke-expression|iex)\s*+\(
          | \[scriptblock\]::create\s*+\(
          | format(?:\.com|\.exe)?\s+(?:[a-z]:|/)
          | sc(?:\.exe)?\s+delete\b
          | reg(?:\.exe)?\s+(?:delete|import|restore)\b
          | vssadmin(?:\.exe)?\s+delete\b
          | wmic(?:\.exe)?\s++shadowcopy\b[^;&|\r\n]*?\bdelete\b
          | (?:powershell|pwsh)(?:\.exe)?['"]?[\s'",@(]++(?:(?![-/–—―]e(?:c|n(?:c(?:o(?:d(?:ed?\w*+)?)?)?)?)?(?=[\s'",]))[-/–—―](?:(?:ep|ex\w*+|w\w*+|v\w*+|o\w*+|if|inp\w*+|psc\w*+|config\w*+|custom\w*+|settings\w*+)\s++(?:"[^"\r\n]*+"|'[^'\r\n]*+'|[^\s;&|()<>"'/-][^\s;&|()<>"']*+)|[\w:]++)[\s'",@(]++)*+[-/–—―]e(?:c|n(?:c(?:o(?:d(?:ed?\w*+)?)?)?)?)?(?=[\s'",])
        )
      | =\s*+(?:invoke-expression|iex)(?=[\s(])"###;

/// Windows command-position deny pattern (`(?ix)`).
pub const WINDOWS_DENY_COMMAND: &str = r###"(?ix)(?:^|[;&|({'\r\n"]|\b(?:cmd|powershell|pwsh)(?:\.exe)?(?:[\s,;=]++|(?=/\w+\s))(?:(?![/-](?:cmd|powershell|pwsh)\b|
        @?(?:(?:[a-z]:)?[\\/\w.-]*[\\/])?
        (?:
            (?:del|erase|rd|rmdir|deltree|diskpart|shutdown|taskkill|bcdedit|cipher\s+/w|
               remove-item|ri|rm|clear-disk|initialize-disk|format-volume|remove-partition|
               remove-volume|stop-computer|restart-computer|stop-process|invoke-expression|iex|
               clear-content|clear-item|clc|cli|set-content)
               (?:\.exe)?(?=[\s/;&"']|,(?=[a-z]:|[\\/.%"'])|$)
          | (?:invoke-expression|iex)\(
          | format(?:\.com|\.exe)?\s+(?:[a-z]:|/)
          | sc(?:\.exe)?\s+delete\b
          | reg(?:\.exe)?\s+(?:delete|import|restore)\b
          | vssadmin(?:\.exe)?\s+delete\b
          | (?:powershell|pwsh)(?:\.exe)?\s+(?:-\w+\s+)*-e(?:nc(?:odedcommand)?)?\s
        ))[/-]\w+\s+)*+|\bset\s+(?:/[ap]\s+)?["']?[\w.#$@-]+=)\s*+(?:call\s+)?
        @?(?:(?:[a-z]:)?[\\/\w.-]*[\\/])?
        (?:
            (?:del|erase|rd|rmdir|deltree|diskpart|shutdown|taskkill|bcdedit|cipher\s+/w|
               remove-item|ri|rm|clear-disk|initialize-disk|format-volume|remove-partition|
               remove-volume|stop-computer|restart-computer|stop-process|invoke-expression|iex|
               clear-content|clear-item|clc|cli|set-content)
               (?:\.exe)?(?=[\s/;&"']|,(?=[a-z]:|[\\/.%"'])|$)
          | (?:invoke-expression|iex)\(
          | format(?:\.com|\.exe)?\s+(?:[a-z]:|/)
          | sc(?:\.exe)?\s+delete\b
          | reg(?:\.exe)?\s+(?:delete|import|restore)\b
          | vssadmin(?:\.exe)?\s+delete\b
          | (?:powershell|pwsh)(?:\.exe)?\s+(?:-\w+\s+)*-e(?:nc(?:odedcommand)?)?\s
        )"###;

/// Windows cmd/PowerShell launch pattern (`(?ix)`).
pub const WINDOWS_DENY_LAUNCH: &str = r###"(?ix)(?:\bcmd(?:\.exe)?|%comspec%|\$\{?env:comspec\}?)["']?(?:[\s,;=]++|(?=/\w+\s))
    (?:(?![-/–—―](?:\bcmd(?:\.exe)?|%comspec%|\$\{?env:comspec\}?)["']?\s)[-/–—―]
        (?:(?:w\w*|ex\w*|ep|arg\w*|ve?|ver\w*|in(?:p\w*)?|if|o(?:ut\w*)?|of|conf\w*|psc\w*|settings\w*|custom\w*|ea|cp)
        (?:[\s:]++(?![-/–—―]|
        @?(?:(?:[a-z]:)?[\\/\w.-]*[\\/])?
        (?:
            (?:del|erase|rd|rmdir|deltree|diskpart|shutdown|taskkill|bcdedit|cipher\s+/w|
               remove-item|ri|rm|clear-disk|initialize-disk|format-volume|remove-partition|
               remove-volume|stop-computer|restart-computer|stop-process|invoke-expression|iex|
               clear-content|clear-item|clc|cli|set-content)
               (?:\.exe)?(?=[\s/;&"']|,(?=[a-z]:|[\\/.%"'])|$)
          | (?:invoke-expression|iex)\(
          | format(?:\.com|\.exe)?\s+(?:[a-z]:|/)
          | sc(?:\.exe)?\s+delete\b
          | reg(?:\.exe)?\s+(?:delete|import|restore)\b
          | vssadmin(?:\.exe)?\s+delete\b
          | (?:powershell|pwsh)(?:\.exe)?\s+(?:-\w+\s+)*-e(?:nc(?:odedcommand)?)?\s
        ))(?![^\s;&|]*?(?:\bcmd(?:\.exe)?|%comspec%|\$\{?env:comspec\}?)["']?\s)(?=\S)[^\s;&|]++
          |[\s:]++(?<=[\s:]:)(?![^\s;&|]*?(?:\bcmd(?:\.exe)?|%comspec%|\$\{?env:comspec\}?)["']?\s)[^\s;&|]*+
          |(?>[\s:]+:)(?=\s))
         |\w+(?::(?![^\s;&|]*?(?:\bcmd(?:\.exe)?|%comspec%|\$\{?env:comspec\}?)["']?\s)[^\s;&|]*+)?)
    \s+)*+\s*+
        @?(?:(?:[a-z]:)?[\\/\w.-]*[\\/])?
        (?:
            (?:del|erase|rd|rmdir|deltree|diskpart|shutdown|taskkill|bcdedit|cipher\s+/w|
               remove-item|ri|rm|clear-disk|initialize-disk|format-volume|remove-partition|
               remove-volume|stop-computer|restart-computer|stop-process|invoke-expression|iex|
               clear-content|clear-item|clc|cli|set-content)
               (?:\.exe)?(?=[\s/;&"']|,(?=[a-z]:|[\\/.%"'])|$)
          | (?:invoke-expression|iex)\(
          | format(?:\.com|\.exe)?\s+(?:[a-z]:|/)
          | sc(?:\.exe)?\s+delete\b
          | reg(?:\.exe)?\s+(?:delete|import|restore)\b
          | vssadmin(?:\.exe)?\s+delete\b
          | (?:powershell|pwsh)(?:\.exe)?\s+(?:-\w+\s+)*-e(?:nc(?:odedcommand)?)?\s
        )
        |\b(?:powershell|pwsh)(?:\.exe)?["']?\s++
    (?:(?![-/–—―]\b(?:powershell|pwsh)(?:\.exe)?["']?\s)[-/–—―]
        (?:(?:w\w*|ex\w*|ep|arg\w*|ve?|ver\w*|in(?:p\w*)?|if|o(?:ut\w*)?|of|conf\w*|psc\w*|settings\w*|custom\w*|ea|cp)
        (?:[\s:]++(?![-/–—―]|
        @?(?:(?:[a-z]:)?[\\/\w.-]*[\\/])?
        (?:
            (?:del|erase|rd|rmdir|deltree|diskpart|shutdown|taskkill|bcdedit|cipher\s+/w|
               remove-item|ri|rm|clear-disk|initialize-disk|format-volume|remove-partition|
               remove-volume|stop-computer|restart-computer|stop-process|invoke-expression|iex|
               clear-content|clear-item|clc|cli|set-content)
               (?:\.exe)?(?=[\s/;&"']|,(?=[a-z]:|[\\/.%"'])|$)
          | (?:invoke-expression|iex)\(
          | format(?:\.com|\.exe)?\s+(?:[a-z]:|/)
          | sc(?:\.exe)?\s+delete\b
          | reg(?:\.exe)?\s+(?:delete|import|restore)\b
          | vssadmin(?:\.exe)?\s+delete\b
          | (?:powershell|pwsh)(?:\.exe)?\s+(?:-\w+\s+)*-e(?:nc(?:odedcommand)?)?\s
        ))(?![^\s;&|]*?\b(?:powershell|pwsh)(?:\.exe)?["']?\s)(?=\S)[^\s;&|]++
          |[\s:]++(?<=[\s:]:)(?![^\s;&|]*?\b(?:powershell|pwsh)(?:\.exe)?["']?\s)[^\s;&|]*+
          |(?>[\s:]+:)(?=\s))
         |(?!(?:ec|e(?:n(?:c(?:o(?:d(?:e(?:d(?:c(?:o(?:m(?:m(?:a(?:n(?:d)?)?)?)?)?)?)?)?)?)?)?)?)?)(?:[\s:]|$))\w+(?::(?![^\s;&|]*?\b(?:powershell|pwsh)(?:\.exe)?["']?\s)[^\s;&|]*+)?)
    \s+)*+(?:["']?[-/–—―](?:ec|e(?:n(?:c(?:o(?:d(?:e(?:d(?:c(?:o(?:m(?:m(?:a(?:n(?:d)?)?)?)?)?)?)?)?)?)?)?)?)?)[\s:]|\s*+
        @?(?:(?:[a-z]:)?[\\/\w.-]*[\\/])?
        (?:
            (?:del|erase|rd|rmdir|deltree|diskpart|shutdown|taskkill|bcdedit|cipher\s+/w|
               remove-item|ri|rm|clear-disk|initialize-disk|format-volume|remove-partition|
               remove-volume|stop-computer|restart-computer|stop-process|invoke-expression|iex|
               clear-content|clear-item|clc|cli|set-content)
               (?:\.exe)?(?=[\s/;&"']|,(?=[a-z]:|[\\/.%"'])|$)
          | (?:invoke-expression|iex)\(
          | format(?:\.com|\.exe)?\s+(?:[a-z]:|/)
          | sc(?:\.exe)?\s+delete\b
          | reg(?:\.exe)?\s+(?:delete|import|restore)\b
          | vssadmin(?:\.exe)?\s+delete\b
          | (?:powershell|pwsh)(?:\.exe)?\s+(?:-\w+\s+)*-e(?:nc(?:odedcommand)?)?\s
        ))"###;

/// Windows cmd variable touching a letter (`%var%` or `!var!`).
pub const WIN_SPLIT_VAR: &str = r#"(?<=[A-Za-z])%[A-Za-z_][\w#$@.{}()-]*+(?::[^%\r\n]*+)?%|%[A-Za-z_][\w#$@.{}()-]*+(?::[^%\r\n]*+)?%(?=[A-Za-z])|(?<=[A-Za-z])![A-Za-z_][\w#$@.{}()-]*+(?::[^!\r\n]*+)?!|![A-Za-z_][\w#$@.{}()-]*+(?::[^!\r\n]*+)?!(?=[A-Za-z])"#;

/// PowerShell `& ('Remove'+'-Item')` call built from string concatenation.
pub const PS_BUILT_CALL: &str = r#"[&.]\s*+\(\s*+((?:'([\w./-]*+)'|"([\w./-]*+)")(?:\s*+\+\s*+(?:'([\w./-]*+)'|"([\w./-]*+)"))++)\s*+\)"#;

/// One quoted piece of a PowerShell built call.
pub const PS_STRING: &str = r#"(?:'([\w./-]*+)'|"([\w./-]*+)")"#;

/// Fast pre-filter for Windows command words.
pub const WIN_COMMAND_WORD: &str = r#"(?i)del|erase|rd|rmdir|deltree|diskpart|shutdown|taskkill|bcdedit|cipher|remove-item|ri|rm|clear-disk|initialize-disk|format-volume|remove-partition|remove-volume|stop-computer|restart-computer|stop-process|invoke-expression|iex|format|sc|reg|vssadmin|clear-content|clear-item|clc|cli|set-content|[-/–—―]e"#;

/// Fast pre-filter for Windows shell words.
pub const WIN_SHELL_WORD: &str = r#"(?i)cmd|comspec|powershell|pwsh"#;

/// Empty positional parameters (`$@`, `$*`, `${@}`, `${*}`).
pub const EMPTY_PARAMS: &str = r"\$(?:[@*]|\{[@*]\})";

/// Literal `$(printf ...)` / `$(echo ...)` command substitution.
pub const LITERAL_OUTPUT: &str = r#"\$\((?:printf|echo)(?:[ \t]+-[A-Za-z]+)*[ \t]+(?:'([^'\n]*)'|"([^"$`\\\n]*)"|([^ \t\n\r\x0c\x0b;&|()<>'"`$\\]+(?:[ \t]+[^ \t\n\r\x0c\x0b;&|()<>'"`$\\]+)*))[ \t]*\)|`(?:printf|echo)(?:[ \t]+-[A-Za-z]+)*[ \t]+(?:'([^'\n]*)'|"([^"$`\\\n]*)"|([^ \t\n\r\x0c\x0b;&|()<>'"`$\\]+(?:[ \t]+[^ \t\n\r\x0c\x0b;&|()<>'"`$\\]+)*))[ \t]*`"#;

/// Simple shell variable assignment `name=value`.
pub const ASSIGN: &str = r#"(?:^|[ \t\n\r\x0c\x0b;&|(])([A-Za-z_][A-Za-z0-9_]*)=(?:'([^'\n]*)'|"?(\$\([^()\n]*\)|`[^`\n]*`)"?|"([^"$`\\\n]*)"|([^ \t\n\r\x0c\x0b;&|()<>'"`$\\]*))"#;

/// Shell variable expansion `$name` or `${name}`.
pub const VAR_USE: &str = r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)";

/// Windows Defender protection changes that require confirmation (`(?i)`).
///
/// Covers `Set/Add-MpPreference`, `reg add ... Windows Defender`,
/// `Set/New-ItemProperty ... Windows Defender`, `MSFT_MpPreference`,
/// `sc stop/config/delete WinDefend`, `Stop/Set/Suspend-Service WinDefend`,
/// and `net stop WinDefend`.
pub const WINDOWS_ASK_TEXT: &str = r#"(?i)\b(?:set|add)-mppreference\b|\breg(?:\.exe)?\s++add\b[^;&|\r\n]*windows\s*+defender|\b(?:set|new)-itemproperty\b[^;&|\r\n]*windows\s*+defender|\bmsft_mppreference\b|\bsc(?:\.exe)?\s++(?:stop|config|delete)\s++windefend\b|\b(?:stop|set|suspend)-service\b[^;&|\r\n]*\bwindefend\b|\bnet(?:\.exe)?\s++stop\s++windefend\b"#;

/// Jarvis CLI agent invocation pattern (`(?ix)`).
pub const JARVIS_AGENT: &str = r#"(?ix)(?:\A|(?<=[\s;&|(`'"\x03\n\x0b\x0c\r\x1c\x1d\x1e\u{0085}\u{2028}\u{2029}]))
        (?:(?:uvx|pipx\s+run|uv\s+(?:tool\s+)?run)\s+)?
        (?:['"][^'"\x03\n\x0b\x0c\r\x1c\x1d\x1e\u{0085}\u{2028}\u{2029}]*[\\/]|(?:[\w.~:%$-]*+[\\/])*+)
        (?:
            (?:pythonw?[\d.]*|pyw?)(?:\.exe)?['"]?(?:\s+-(?!m\s+jarvis(?:\.cli)?\s)[\w.-]++)*+
            \s+-m\s+jarvis(?:\.cli)?
            \s+(?:run|serve|connect|mcp|discover|replay)\b
          | go(?:\.exe)?['"]?\s+run\s+(?:-[\w.=-]++\s++)*+(?:\.[\\/])?cmd[\\/]jarvis['"]?
            \s+(?:run|serve|connect|mcp|discover|replay)\b
          | jarvis
            (?:
                (?:-client)?(?:\.(?:exe|cmd|bat))?['"]?\s+(?:run|serve|connect|mcp|discover|replay)\b
              | -brain(?:\.(?:exe|cmd|bat))?['"]?(?=\s|[;&|`)]|\z)
              | -(?:windows(?:\.exe)?|linux)['"]?
                (?=\s+(?:--fake\s+)?--(?:text|mode|private|brain|yes|yolo|confirm(?:ations)?|seconds)\b|\s+connect\b)
            )
        )"#;

/// Secondary Jarvis CLI invocation pattern (`(?ix)`).
pub const JARVIS_AGENT_V1: &str = r#"(?ix)(?:\A|(?<=[\s;&|(`'"\x03\n\x0b\x0c\r\x1c\x1d\x1e\u{0085}\u{2028}\u{2029}]))
        (?:
            (?:[\w.~:%$-]*[\\/])*(?:python[\d.]*|py)(?:\.exe)?['"]?(?:\s+-[\w.]+)*
            \s+-m\s+jarvis(?:\.cli)?
          | (?:(?:uvx|pipx\s+run|uv\s+(?:tool\s+)?run)\s+)?
            (?:['"][^'"\x03\n\x0b\x0c\r\x1c\x1d\x1e\u{0085}\u{2028}\u{2029}]*[\\/]|(?:[\w.~:%$-]*[\\/])*)jarvis(?:-client)?(?:\.exe)?['"]?
        )
        \s+(?:run|serve|connect|mcp|discover|replay)\b"#;

/// CLI flags that disable confirmations or enable unchecked live/yolo mode (`(?i)`).
pub const CHECKS_OFF: &str = r#"(?i)(?<!\S)(?:--y[\w-]*|-yolo\b|--no-c[\w-]*|--confirmations(?:\s+|=)['"]?off\b|--confirm(?:\s+|=)['"]?yes\b)"#;

/// Single- or double-quoted shell string without line breaks.
pub const QUOTED: &str = r#"'[^'\x03\n\x0b\x0c\r\x1c\x1d\x1e\u{0085}\u{2028}\u{2029}]*'|"[^"\x03\n\x0b\x0c\r\x1c\x1d\x1e\u{0085}\u{2028}\u{2029}]*""#;

/// Shell command terminator (separator or line break).
pub const COMMAND_END: &str = r#"[;&|`)\x03\n\x0b\x0c\r\x1c\x1d\x1e\u{0085}\u{2028}\u{2029}]"#;

/// Backslash followed by any `LINE_BREAKS` character.
pub const CONTINUATION: &str = r#"\\[\x03\n\x0b\x0c\r\x1c\x1d\x1e\u{0085}\u{2028}\u{2029}]"#;

/// Backslash followed by CRLF (`\\\r\n`).
pub const CRLF_CONTINUATION: &str = r#"\\\r\n"#;
