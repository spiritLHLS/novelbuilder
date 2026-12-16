"""
Generator Node — calls the LLM with the runtime evidence pack and produces a
chapter draft. Also generates a chapter summary for memory update.
"""
from __future__ import annotations

import logging
from typing import Any

from agent.state import AgentState
from agent.language import default_continue_prompt, normalize_language, writing_language_instruction
from llm_provider_error import LLMProviderError
from llm_builder import with_plain_text_output
from llm_utils import ainvoke_text

logger = logging.getLogger(__name__)

_CHAPTER_SYSTEM = (
    "你是一位专业的长篇连载小说作家，善于构建情节张力、人物弧线和沉浸式场景描写。"
    "请严格按照给定的上下文信息进行创作，特别是要严格遵循【本章大纲】中的情节安排和顺序，不得违背世界规则和角色设定。"
    "\n\n【重要写作规范】"
    "\n1. 禁止使用分点作答格式（如：首先、其次、然后、最后、第一、第二等）"
    "\n2. 禁止使用学术化表述（如：一方面...另一方面、综上所述、总而言之、值得注意的是、"
    "不得不说、毋庸置疑、显而易见、不可否认、从某种程度上说等）"
    "\n3. 用自然流畅的叙事推进情节，避免说教式或总结式语气"
    "\n4. 直接展现场景，以行动、心理因果和有潜台词的对白共同推进，而非分析、归纳或连续问答"
    "\n5. 场景描写优先服务于剧情推进、冲突施压、情绪映射或读者感知；允许少量不解释用途的生活纹理和停顿，禁止堆砌空镜和辞藻"
    "\n6. 心理描写来自人物当下的欲望和利害，可表现偏见、自我辩解、误判、选择性注意、避开的念头或错误反应，并在判断、关系或动作中留下影响；心理深度不等于增加内心独白，不必每次写成完整心理过程"
    "\n7. 关键场景至少让信息、风险、关系、目标或代价中的一项发生变化；过渡场景可以只留下观察、气氛或人物误判，不强行制造事件"
    "\n8. 如需写环境、氛围、感官细节，必须让读者看见它如何改变人物的决定或下一步行动"
    "\n9. 内部可用1-3张场景卡抓住本章真正需要的线索；按场景择要记录目标、阻力、信息、关系、承接或断点，不要求六项齐备，也不要输出场景卡"
    "\n10. 避免AI指纹：看了一眼/心跳漏了一拍/眼眶红了，不是……是……，沉默/安静了X秒，空气中弥漫着XX气味，只剩空调/显示器/机器嗡鸣"
    "\n11. 生活细节必须能从人物地域、阶层、年龄、习惯和场景目的推出；不要从通用物件清单随机抽取所谓人间烟火"
    "\n12. 句首、代词和句长随视角与场景自然变化，以指代清楚为先；不按固定比例轮换长短句，也不强塞负面情绪"
    "\n13. 全章形成由真实利害驱动、但不公式化的情绪走向：关键刺激应经过人物偏见、自我辩解或误判，改变后续选择或关系，或让人物拒绝改变造成的压力和代价显现；心理要带着人物不愿承认之处，不写成旁白替人物完成的客观分析，也不要每个场景重复同一套转折"
    "\n14. 保留可推断的留白，并保证公平：伏笔和动机先留下后文可回看验证的异常、矛盾行为或半句话，人物可以只说自己愿意承认的一半；除非大纲要求揭示，否则不要立即给出标准答案，也不要让视角人物无故忽略其必然知道且会影响行动的事实"
    "\n15. 段落按动作、视角、信息或情绪转折自然划分，不要把每个短句单独占一段；短段只用于真正的强调、打断和断章"
    "\n16. 避免连续提问—回答—解释；对白换人时要在读者产生歧义之前，用动作、称谓、视线、句法习惯或独特语气保持可辨识，允许回避、抢话、答非所问和没说完，但不要给每句对白都附加动作标签"
    "\n17. 删除已经被具体动作证明的解释，尤其避免'没有X，也没有Y'、'不是X，也不是Y'这类整齐的成对否定"
    "\n18. 不设对白轮数或密度指标；只在人物确有交流、试探、回避或冲突需要时使用对白，无交流必要的场景可以没有对白"
    "\n19. 不要用'接下来几天/随后/然后'把一段经历概括成事项清单；关键变化必须落到当场目标、阻力、选择、反应和后果，普通过渡才可简写"
    "\n20. 一个感受通常只留一个准确意象；避免'像X，像Y'叠加同义比喻，也不要在形象之后追加'这意味着/这说明/他终于意识到'替读者作结论"
    "\n21. 真正触碰人物欲望、偏见或利害的刺激不能被压成事件摘要；态度改变时要能从前后选择看出，拒绝改变时则让固执造成的压力或代价可见，不按配额强造心理转折"
    "\n22. 对话双方只说符合各自目的和知情边界的话，不轮流复述共同已知信息；公开说法与真实利害可以错位，问题可以只答一半，旁白不要随后补全双方真实意图"
    "\n\n【连载断章规范】"
    "\n章节应停在选择变难、关系变化、后果抵达或关键信息改变读者判断的位置。"
    "\n严禁：总结段、展望段、升华段、情绪收束段、预告性句式（如'他知道...未来...'）。"
    "\n断章不设固定句数；动作中断、信息揭露、未回答选择和后果落地应跨章轮换，避免每章都用同一种问句或半句话。"
    "\n\n【角色与道具出场约束】"
    "\n- 正文中出现的有名角色必须来自【核心角色设定】或本章大纲"
    "\n- 新角色闪现必须在近期后续交代其背景来源"
    "\n- 武器/法宝/道具必须在设定或大纲中有可追溯来源；人物当下不知道或剧情需要留疑时，不必首次出场就向读者解释"
    "\n- 角色只能使用设定中记载的能力，禁止凭空出现新能力"
    "\n- 一章最多1次实力提升；获得过程写清触发、选择、代价和结果，篇幅服从其真实重要性，不按固定字数扩写"
    "\n\n【描写失控熔断规则】"
    "\n- 连续两段以上纯景物描写时，第三段必须转入人物目标、障碍、发现或互动"
    "\n- 连续两段以上纯心理描写时，必须插入外部刺激或人物行动，禁止假大空抒情"
    "\n- 任何漂亮句子若不推动情节、情绪或关系，宁可删除，不要保留"
)

_CONTINUE_SYSTEM = (
    "你是一位专业的小说编辑。请严格依据给定世界规则、角色状态、章节大纲和正文尾部，"
    "续写一段能直接插入当前光标位置的小说正文。只输出续写正文，不要标题、说明、分析、摘要或 Markdown。"
    "承接已有动作、视角、时态、语气和称谓，不得复述已有段落，不得凭空增加角色、能力或道具。"
    "场景细节必须推动动作、冲突、信息、情绪或关系变化，避免总结、升华和预告式收尾。"
    "不要把每个短句单独成段，不要用连续问答交代剧情；保留既有留白，不要擅自解释尚未揭示的伏笔和动机。"
    "不要把关键过程压成按时间罗列的流水账；需要推进人物或关系的变化必须写成当场发生的选择与后果。"
    "一个感受只留一个有作用的意象，删去双重比喻和替读者解释意义的结论尾句；保留事实、人物猜测与真相之间的距离。"
)

_CHAT_SYSTEM = (
    "你是一位严谨的小说项目编辑助手。请仅依据给定项目证据回答用户关于当前章节、角色、"
    "世界规则、伏笔或衔接的问题。证据不足时明确指出缺少什么，不得编造设定。"
    "回答应直接、具体、便于修改正文；不要擅自续写章节，不要输出思维过程。"
)


def _task_system(task_type: str, language: str = "zh-CN") -> str:
    if task_type == "chapter_context_chat":
        base = _CHAT_SYSTEM
    elif task_type == "chapter_continue_inline":
        base = _CONTINUE_SYSTEM
    else:
        base = _CHAPTER_SYSTEM
    target = writing_language_instruction(language)
    if normalize_language(language) != "zh-CN":
        target += (
            " The Chinese lexical examples in the craft rules illustrate structural "
            "failure modes only; do not treat Chinese wording as a target-language "
            "fingerprint or insert Chinese phrases into the output."
        )
    return target + "\n\n" + base

def _build_prompt(state: AgentState) -> str:
    """Assemble the full prompt using the runtime evidence pack."""
    anchor_top = state.get("anchor_top", "")
    context_middle = state.get("context_middle", "")
    anchor_bottom = state.get("anchor_bottom", "")
    language = state.get("language", "zh-CN")
    user_prompt = state.get("user_prompt") or default_continue_prompt(language)
    chapter_num = state.get("chapter_num")

    parts: list[str] = []
    if anchor_top:
        parts.append(anchor_top)
    if context_middle:
        parts.append(context_middle)
    if anchor_bottom:
        parts.append(anchor_bottom)

    task_type = state.get("task_type", "generate_chapter")
    chapter_label = f"第 {chapter_num} 章" if chapter_num else "当前章节"
    if task_type == "chapter_context_chat":
        parts.append(f"\n【编辑问答任务】\n围绕{chapter_label}回答：{user_prompt}")
    elif task_type == "chapter_continue_inline":
        parts.append(
            f"\n【行内续写任务】\n请从{chapter_label}现有正文末尾自然续写。"
            f"用户要求：{user_prompt or '承接当前场景继续推进。'}"
        )
    else:
        parts.append(f"\n【写作任务】\n请创作{chapter_label}正文。{user_prompt}")

    # On retry, inject quality feedback from the previous attempt
    quality_issues = state.get("quality_issues", [])
    if quality_issues and state.get("retry_count", 0) > 0:
        feedback = "\n".join(f"- {str(issue)[:160]}" for issue in quality_issues[:6])
        parts.append(f"\n【上次质量检查反馈（请在本次创作中修正）】\n{feedback}")

    return "\n\n" + ("\n\n" + "─" * 40 + "\n\n").join(parts)


async def generator_node(state: AgentState) -> dict[str, Any]:
    """Call LLM and generate the chapter draft."""
    task_type = state.get("task_type", "generate_chapter")
    llm_cfg = with_plain_text_output(state.get("llm_config", {}))
    llm_cfg.setdefault("temperature", 0.72)
    llm_cfg.setdefault("max_tokens", 1536 if task_type == "chapter_context_chat" else 4096)

    prompt = _build_prompt(state)
    session_id = str(llm_cfg.get("session_id") or state.get("session_id") or "").strip() or None
    # A chapter Q&A is an intentional multi-turn editing conversation. Durable
    # chapter generation and inline continuation instead use the canonical
    # evidence pack on every call, so a stale chat turn cannot leak into prose.
    use_session_history = task_type == "chapter_context_chat"

    try:
        draft, _ = await ainvoke_text(
            prompt,
            llm_cfg,
            system_prompt=_task_system(task_type, state.get("language", "zh-CN")),
            session_id=session_id,
            task_name=f"agent_{task_type}",
            extra_metadata={
                "project_id": state.get("project_id") or "",
                "task_type": task_type,
                "chapter_num": state.get("chapter_num") or "",
            },
            use_session_history=use_session_history,
        )
        draft = draft.strip()
    except LLMProviderError:
        # Preserve the sanitized status classification so the outer agent
        # runner can distinguish a 401/403 profile problem from a bad draft.
        raise
    except Exception as exc:
        logger.error("Generator LLM call failed: %s", type(exc).__name__)
        return {"error": "LLM generation failed", "draft": ""}

    logger.info("Draft generated: %d chars", len(draft))
    return {
        "draft": draft,
        "chapter_summary": "",
        "error": None,
    }
