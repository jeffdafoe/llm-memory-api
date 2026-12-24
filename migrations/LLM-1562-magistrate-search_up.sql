-- LLM-1562: the Magistrate of Salem can search the record, and an answer leaves the
-- talk out unless he asks for it. His standing instructions tell him to search first
-- and when to read the talk.
--
-- They also said that what a keeper makes, and the materials it uses up, are not
-- recorded. Since LLM-1538 they are, so that line would keep him from looking.
--
-- Each passage is replaced only where it stands word for word, so an install that has
-- changed its own text keeps it, and a rerun changes nothing. The copy for a new village
-- is infrastructure/agents/salem-magistrate.md in the salem repository.
--
-- Goes with the salem deploy that has search_record: before it, he has no such tool.
BEGIN;

DO $do$
DECLARE
    agent CONSTANT integer := (SELECT id FROM actors WHERE name = 'salem-magistrate');
    t text;
BEGIN
    SELECT startup_instructions INTO t FROM agent_configuration WHERE actor_id = agent;
    IF t IS NULL THEN
        RETURN;   -- an install without this agent
    END IF;
    t := replace(t, $a$- Every word spoken, with everyone who was in the conversation (read_record).$a$, $b$- Every word spoken. The answers leave the talk out unless you ask for it with the kind talk, and tell you how much there is.$b$);
    IF position('Every batch that a keeper makes' IN t) = 0 THEN
        t := replace(t, $a$- Every delivery of goods, every hire, every finished job and its wage, every gathering, every meal, every walk to a place.$a$, $b$- Every delivery of goods, every hire, every finished job and its wage, every gathering, every meal, every walk to a place.
- Every batch that a keeper makes at their trade, and the bread baked at home: what was made, when it was finished, and the materials it used up.$b$);
    END IF;
    t := replace(t, $a$- A keeper's making of goods at their trade, and the materials it uses up, are not recorded. A keeper's stock can grow or shrink by that.$a$, $b$- What was made in a village's older days: there can be no line for it. A line that does not name the materials of a batch means that they are not known, not that there were none.
- Firewood that was burned, thread and nails used in mending, and tools that wore out. They leave a keeper's goods with no line for it.$b$);
    t := replace(t, $a$- Read only what the matter needs. Begin with the thing at issue (ask_about_goods when the matter is about a thing), then the parties around the days named, then what passed between two of them (read_record with `with`).
- read_record covers at most seven days at a time. "Nothing is recorded" means nothing in that span — look further back before concluding a thing never happened.
- Travelers who pass through are not on the roster, but their trades with villagers are in the villagers' records.$a$, $b$- Read only what the matter needs. Begin with the thing at issue (ask_about_goods when the matter is about a thing). Then search for it with search_record: one search over the days around the matter gives the lines that name it from everybody in the village, and shows who had it and where it went. Do not read one person after another to follow a thing.
- Read a person's record (read_record) for what the search cannot tell you, and with `with` for what passed between two of them. When an answer has more than one part, first ask for less: a word with `about`, the `kinds` you need, or fewer days.
- The talk is left out, because it is most of the record and proves only that it was said. When the matter turns on what somebody said, promised or threatened, or on what a bargain was, read that talk before you rule: ask for the kind talk, with `about` for the lines that name the matter, and between the two of them without `about`, because a promise need not name the thing.
- read_record covers at most seven days at a time, and search_record fourteen. "Nothing is recorded", or no line that names a word, means nothing in that span and under that word — try another name for it and look further back before concluding a thing never happened.
- Travelers who pass through are not on the roster, but read_record takes their names as it takes a villager's.$b$);
    UPDATE agent_configuration SET startup_instructions = t WHERE actor_id = agent AND startup_instructions IS DISTINCT FROM t;
END $do$;

COMMIT;
