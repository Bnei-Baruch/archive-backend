"""Question-like site searches from Chronicles (search events), for picking gold-set queries.

Input: the search-year export of ~/projects/archive-analytics (queries/scan_sample.sh, part-*.jsonl.gz).
Output: a CSV of question-like first-page searches (>=4 words or a question word) per UI language with devices,
searches, no-click and no-result counts; prints the top lists. Aggregates only, no user identifiers.

  python3 misc/search_gold/chronicles_questions.py /Volumes/Data/archive-analytics-data/search-year \
      /Volumes/Data/archive-analytics-data/idea-queries.csv

Then drop autocomplete picks (titles with ">"), article titles that read as questions ("... in the work",
"... בעבודה", "... в духовной работе"), filters ("content_type:") and fragments; see README.md.
"""
import sys, duckdb
src = sys.argv[1].rstrip("/")
c = duckdb.connect(); c.sql("set TimeZone='UTC'")
c.sql(f"""create table raw as select * from read_json('{src}/**/part-*.jsonl.gz', format='newline_delimited',
  columns={{'id':'VARCHAR','created_at':'TIMESTAMPTZ','client_event_type':'VARCHAR','user_id':'VARCHAR','data':'JSON','device':'VARCHAR'}})""")
c.sql("""create table e as select * exclude(rn) from (select *, row_number() over (partition by user_id, client_event_type, created_at, data::varchar order by id) rn from raw where device<>'bot') where rn=1""")
c.sql("""create table s as select user_id, data->'search_request'->>'searchId' sid,
  lower(trim(regexp_replace(data->'search_request'->>'q','\\s+',' ','g'))) q, coalesce(data->>'ui_language','?') ui,
  (data->'search_results'->'search_result'->'hits'->>'total')::int total,
  coalesce((data->'search_request'->>'pageNo')::int,1) page_no
  from e where client_event_type='search'""")
c.sql("create table clicks as select data->>'searchId' sid, min((data->>'rank')::int) best_rank from e where client_event_type='search-selected' group by 1")
c.sql("""create table s1 as select s.*, best_rank, len(string_split(q,' ')) nw from s left join clicks using(sid) where page_no=1 and q is not null""")
# смысловые: >=4 слов или вопросительное слово
c.sql(r"""create table idea as select * from s1 where nw>=4 or regexp_matches(q,
 '(^|\s)(как|почему|зачем|что такое|что делать|чем|где|когда|how|why|what|where|when|איך|למה|מדוע|מה זה|מהו|מהי|cómo|por qué|qué|wie|warum|was ist|comment|pourquoi)(\s|$)')""")
def show(t, sql, n=None):
    print(f"\n## {t}"); df=c.sql(sql).df(); print(df.to_string(index=False, max_colwidth=90))
show("Доля смысловых", "select count(*) all_searches, (select count(*) from idea) idea, round(100.0*(select count(*) from idea)/count(*),1) pct, (select count(distinct user_id) from idea) idea_users from s1")
show("Смысловые по языку UI", "select ui, count(*) n, round(100.0*count(*) filter(where total=0)/count(*)) no_res_pct, round(100.0*count(*) filter(where best_rank is null)/count(*)) no_click_pct from idea group by 1 order by 2 desc limit 10")
show("Обычные (для сравнения)", "select round(100.0*count(*) filter(where total=0)/count(*)) no_res_pct, round(100.0*count(*) filter(where best_rank is null)/count(*)) no_click_pct, round(avg(best_rank),1) avg_rank from s1 where sid not in (select sid from idea)")
show("Смысловые: avg rank клика", "select round(avg(best_rank),1) avg_rank, round(100.0*count(*) filter(where best_rank>=3)/count(best_rank)) click_rank_ge4_pct from idea")
# топ запросов, которые задавали >=2 разных устройства
for lang in ['he','ru','en','es']:
    show(f"Топ смысловых, ui={lang} (>=2 устройств)", f"""select q, count(distinct user_id) users, count(*) n,
      round(100.0*count(*) filter(where best_rank is null)/count(*)) no_click, round(avg(total)) hits
      from idea where ui='{lang}' group by q having count(distinct user_id)>=2 order by users desc, n desc limit 25""")
c.sql(f"copy (select q, ui, count(distinct user_id) users, count(*) n, count(*) filter(where best_rank is null) no_click, count(*) filter(where total=0) no_res, round(avg(best_rank),1) avg_rank from idea group by 1,2 order by users desc, n desc) to '{sys.argv[2]}' (header, delimiter ',')")
