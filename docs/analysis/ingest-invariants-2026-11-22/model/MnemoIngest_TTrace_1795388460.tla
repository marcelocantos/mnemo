---- MODULE MnemoIngest_TTrace_1795388460 ----
EXTENDS Sequences, TLCExt, MnemoIngest, Toolbox, Naturals, TLC

_expression ==
    LET MnemoIngest_TEExpression == INSTANCE MnemoIngest_TEExpression
    IN MnemoIngest_TEExpression!expression
----

_trace ==
    LET MnemoIngest_TETrace == INSTANCE MnemoIngest_TETrace
    IN MnemoIngest_TETrace!trace
----

_inv ==
    ~(
        TLCGet("level") = Len(_TETrace)
        /\
        dirty = ([W1 |-> FALSE])
        /\
        nextIno = (2)
        /\
        st = ([W1 |-> "end", B |-> "end"])
        /\
        tries = ([W1 |-> 0, B |-> 0])
        /\
        evt = (TRUE)
        /\
        dec = ([W1 |-> [off |-> 0, restarted |-> TRUE], B |-> [off |-> 0, restarted |-> TRUE]])
        /\
        dbC = ([P1 |-> [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 2, have |-> TRUE, gino |-> 1, gepoch |-> 1, gcontent |-> <<>>, exists |-> TRUE]])
        /\
        epoch = (2)
        /\
        ino = (1)
        /\
        crashes = (1)
        /\
        mtime = (4)
        /\
        rows = ({[key |-> <<"x", 1>>, rid |-> 2], [key |-> <<"o", 1>>, rid |-> 1]})
        /\
        nextRid = (4)
        /\
        content = (<<3>>)
        /\
        skipped = ({})
        /\
        muts = (3)
        /\
        mem = ([P1 |-> [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 2, have |-> TRUE, ino |-> 1, known |-> TRUE]])
        /\
        tag = (TRUE)
        /\
        up = (TRUE)
        /\
        nextKey = (2)
        /\
        retry = ([P1 |-> FALSE])
        /\
        snap = ([W1 |-> [ino |-> 1, size |-> 1, mtime |-> 3, content |-> <<2>>, epoch |-> 1, start |-> 0, end |-> 1, restarted |-> TRUE], B |-> [ino |-> 1, size |-> 0, mtime |-> 2, content |-> <<>>, epoch |-> 1, start |-> 0, end |-> 0, restarted |-> TRUE]])
    )
----

_init ==
    /\ epoch = _TETrace[1].epoch
    /\ dbC = _TETrace[1].dbC
    /\ content = _TETrace[1].content
    /\ mtime = _TETrace[1].mtime
    /\ tag = _TETrace[1].tag
    /\ dirty = _TETrace[1].dirty
    /\ snap = _TETrace[1].snap
    /\ evt = _TETrace[1].evt
    /\ dec = _TETrace[1].dec
    /\ nextIno = _TETrace[1].nextIno
    /\ st = _TETrace[1].st
    /\ nextRid = _TETrace[1].nextRid
    /\ muts = _TETrace[1].muts
    /\ ino = _TETrace[1].ino
    /\ crashes = _TETrace[1].crashes
    /\ rows = _TETrace[1].rows
    /\ up = _TETrace[1].up
    /\ skipped = _TETrace[1].skipped
    /\ nextKey = _TETrace[1].nextKey
    /\ retry = _TETrace[1].retry
    /\ tries = _TETrace[1].tries
    /\ mem = _TETrace[1].mem
----

_next ==
    /\ \E i,j \in DOMAIN _TETrace:
        /\ \/ /\ j = i + 1
              /\ i = TLCGet("level")
        /\ epoch  = _TETrace[i].epoch
        /\ epoch' = _TETrace[j].epoch
        /\ dbC  = _TETrace[i].dbC
        /\ dbC' = _TETrace[j].dbC
        /\ content  = _TETrace[i].content
        /\ content' = _TETrace[j].content
        /\ mtime  = _TETrace[i].mtime
        /\ mtime' = _TETrace[j].mtime
        /\ tag  = _TETrace[i].tag
        /\ tag' = _TETrace[j].tag
        /\ dirty  = _TETrace[i].dirty
        /\ dirty' = _TETrace[j].dirty
        /\ snap  = _TETrace[i].snap
        /\ snap' = _TETrace[j].snap
        /\ evt  = _TETrace[i].evt
        /\ evt' = _TETrace[j].evt
        /\ dec  = _TETrace[i].dec
        /\ dec' = _TETrace[j].dec
        /\ nextIno  = _TETrace[i].nextIno
        /\ nextIno' = _TETrace[j].nextIno
        /\ st  = _TETrace[i].st
        /\ st' = _TETrace[j].st
        /\ nextRid  = _TETrace[i].nextRid
        /\ nextRid' = _TETrace[j].nextRid
        /\ muts  = _TETrace[i].muts
        /\ muts' = _TETrace[j].muts
        /\ ino  = _TETrace[i].ino
        /\ ino' = _TETrace[j].ino
        /\ crashes  = _TETrace[i].crashes
        /\ crashes' = _TETrace[j].crashes
        /\ rows  = _TETrace[i].rows
        /\ rows' = _TETrace[j].rows
        /\ up  = _TETrace[i].up
        /\ up' = _TETrace[j].up
        /\ skipped  = _TETrace[i].skipped
        /\ skipped' = _TETrace[j].skipped
        /\ nextKey  = _TETrace[i].nextKey
        /\ nextKey' = _TETrace[j].nextKey
        /\ retry  = _TETrace[i].retry
        /\ retry' = _TETrace[j].retry
        /\ tries  = _TETrace[i].tries
        /\ tries' = _TETrace[j].tries
        /\ mem  = _TETrace[i].mem
        /\ mem' = _TETrace[j].mem

\* Uncomment the ASSUME below to write the states of the error trace
\* to the given file in Json format. Note that you can pass any tuple
\* to `JsonSerialize`. For example, a sub-sequence of _TETrace.
    \* ASSUME
    \*     LET J == INSTANCE Json
    \*         IN J!JsonSerialize("MnemoIngest_TTrace_1795388460.json", _TETrace)

=============================================================================

 Note that you can extract this module `MnemoIngest_TEExpression`
  to a dedicated file to reuse `expression` (the module in the 
  dedicated `MnemoIngest_TEExpression.tla` file takes precedence 
  over the module `MnemoIngest_TEExpression` below).

---- MODULE MnemoIngest_TEExpression ----
EXTENDS Sequences, TLCExt, MnemoIngest, Toolbox, Naturals, TLC

expression == 
    [
        \* To hide variables of the `MnemoIngest` spec from the error trace,
        \* remove the variables below.  The trace will be written in the order
        \* of the fields of this record.
        epoch |-> epoch
        ,dbC |-> dbC
        ,content |-> content
        ,mtime |-> mtime
        ,tag |-> tag
        ,dirty |-> dirty
        ,snap |-> snap
        ,evt |-> evt
        ,dec |-> dec
        ,nextIno |-> nextIno
        ,st |-> st
        ,nextRid |-> nextRid
        ,muts |-> muts
        ,ino |-> ino
        ,crashes |-> crashes
        ,rows |-> rows
        ,up |-> up
        ,skipped |-> skipped
        ,nextKey |-> nextKey
        ,retry |-> retry
        ,tries |-> tries
        ,mem |-> mem
        
        \* Put additional constant-, state-, and action-level expressions here:
        \* ,_stateNumber |-> _TEPosition
        \* ,_epochUnchanged |-> epoch = epoch'
        
        \* Format the `epoch` variable as Json value.
        \* ,_epochJson |->
        \*     LET J == INSTANCE Json
        \*     IN J!ToJson(epoch)
        
        \* Lastly, you may build expressions over arbitrary sets of states by
        \* leveraging the _TETrace operator.  For example, this is how to
        \* count the number of times a spec variable changed up to the current
        \* state in the trace.
        \* ,_epochModCount |->
        \*     LET F[s \in DOMAIN _TETrace] ==
        \*         IF s = 1 THEN 0
        \*         ELSE IF _TETrace[s].epoch # _TETrace[s-1].epoch
        \*             THEN 1 + F[s-1] ELSE F[s-1]
        \*     IN F[_TEPosition - 1]
    ]

=============================================================================



Parsing and semantic processing can take forever if the trace below is long.
 In this case, it is advised to uncomment the module below to deserialize the
 trace from a generated binary file.

\*
\*---- MODULE MnemoIngest_TETrace ----
\*EXTENDS IOUtils, MnemoIngest, TLC
\*
\*trace == IODeserialize("MnemoIngest_TTrace_1795388460.bin", TRUE)
\*
\*=============================================================================
\*

---- MODULE MnemoIngest_TETrace ----
EXTENDS MnemoIngest, TLC

trace == 
    <<
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "idle", B |-> "start"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> FALSE], B |-> [off |-> 0, restarted |-> FALSE]],dbC |-> [P1 |-> [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 0, have |-> FALSE, gino |-> 0, gepoch |-> 0, gcontent |-> <<>>, exists |-> FALSE]],epoch |-> 0,ino |-> 1,crashes |-> 0,mtime |-> 1,rows |-> {},nextRid |-> 2,content |-> <<1>>,skipped |-> {},muts |-> 0,mem |-> [P1 |-> [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 0, have |-> FALSE, ino |-> 0, known |-> FALSE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "idle", B |-> "decided"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> FALSE], B |-> [off |-> 0, restarted |-> FALSE]],dbC |-> [P1 |-> [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 0, have |-> FALSE, gino |-> 0, gepoch |-> 0, gcontent |-> <<>>, exists |-> FALSE]],epoch |-> 0,ino |-> 1,crashes |-> 0,mtime |-> 1,rows |-> {},nextRid |-> 2,content |-> <<1>>,skipped |-> {},muts |-> 0,mem |-> [P1 |-> [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 0, have |-> FALSE, ino |-> 0, known |-> FALSE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "idle", B |-> "parsed"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> FALSE], B |-> [off |-> 0, restarted |-> FALSE]],dbC |-> [P1 |-> [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 0, have |-> FALSE, gino |-> 0, gepoch |-> 0, gcontent |-> <<>>, exists |-> FALSE]],epoch |-> 0,ino |-> 1,crashes |-> 0,mtime |-> 1,rows |-> {},nextRid |-> 2,content |-> <<1>>,skipped |-> {},muts |-> 0,mem |-> [P1 |-> [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 0, have |-> FALSE, ino |-> 0, known |-> FALSE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 1, size |-> 1, mtime |-> 1, content |-> <<1>>, epoch |-> 0, start |-> 0, end |-> 1, restarted |-> FALSE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "idle", B |-> "end"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> FALSE], B |-> [off |-> 0, restarted |-> FALSE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, gino |-> 1, gepoch |-> 0, gcontent |-> <<1>>, exists |-> TRUE]],epoch |-> 0,ino |-> 1,crashes |-> 0,mtime |-> 1,rows |-> {[key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 2,content |-> <<1>>,skipped |-> {},muts |-> 0,mem |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, ino |-> 1, known |-> TRUE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 1, size |-> 1, mtime |-> 1, content |-> <<1>>, epoch |-> 0, start |-> 0, end |-> 1, restarted |-> FALSE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "idle", B |-> "end"],tries |-> [W1 |-> 0, B |-> 0],evt |-> TRUE,dec |-> [W1 |-> [off |-> 0, restarted |-> FALSE], B |-> [off |-> 0, restarted |-> FALSE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, gino |-> 1, gepoch |-> 0, gcontent |-> <<1>>, exists |-> TRUE]],epoch |-> 1,ino |-> 1,crashes |-> 0,mtime |-> 2,rows |-> {[key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 2,content |-> <<>>,skipped |-> {},muts |-> 1,mem |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, ino |-> 1, known |-> TRUE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 1, size |-> 1, mtime |-> 1, content |-> <<1>>, epoch |-> 0, start |-> 0, end |-> 1, restarted |-> FALSE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "idle", B |-> "idle"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> FALSE], B |-> [off |-> 0, restarted |-> FALSE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, gino |-> 1, gepoch |-> 0, gcontent |-> <<1>>, exists |-> TRUE]],epoch |-> 1,ino |-> 1,crashes |-> 1,mtime |-> 2,rows |-> {[key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 2,content |-> <<>>,skipped |-> {},muts |-> 1,mem |-> [P1 |-> [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 0, have |-> FALSE, ino |-> 0, known |-> FALSE]],tag |-> FALSE,up |-> FALSE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "idle", B |-> "start"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> FALSE], B |-> [off |-> 0, restarted |-> FALSE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, gino |-> 1, gepoch |-> 0, gcontent |-> <<1>>, exists |-> TRUE]],epoch |-> 1,ino |-> 1,crashes |-> 1,mtime |-> 2,rows |-> {[key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 2,content |-> <<>>,skipped |-> {},muts |-> 1,mem |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, ino |-> 0, known |-> TRUE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "idle", B |-> "decided"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> FALSE], B |-> [off |-> 0, restarted |-> TRUE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, gino |-> 1, gepoch |-> 0, gcontent |-> <<1>>, exists |-> TRUE]],epoch |-> 1,ino |-> 1,crashes |-> 1,mtime |-> 2,rows |-> {[key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 2,content |-> <<>>,skipped |-> {},muts |-> 1,mem |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, ino |-> 0, known |-> TRUE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "idle", B |-> "parsed"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> FALSE], B |-> [off |-> 0, restarted |-> TRUE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, gino |-> 1, gepoch |-> 0, gcontent |-> <<1>>, exists |-> TRUE]],epoch |-> 1,ino |-> 1,crashes |-> 1,mtime |-> 2,rows |-> {[key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 2,content |-> <<>>,skipped |-> {},muts |-> 1,mem |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, ino |-> 0, known |-> TRUE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 1, size |-> 0, mtime |-> 2, content |-> <<>>, epoch |-> 1, start |-> 0, end |-> 0, restarted |-> TRUE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "idle", B |-> "parsed"],tries |-> [W1 |-> 0, B |-> 0],evt |-> TRUE,dec |-> [W1 |-> [off |-> 0, restarted |-> FALSE], B |-> [off |-> 0, restarted |-> TRUE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, gino |-> 1, gepoch |-> 0, gcontent |-> <<1>>, exists |-> TRUE]],epoch |-> 1,ino |-> 1,crashes |-> 1,mtime |-> 3,rows |-> {[key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 3,content |-> <<2>>,skipped |-> {},muts |-> 2,mem |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, ino |-> 0, known |-> TRUE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 1, size |-> 0, mtime |-> 2, content |-> <<>>, epoch |-> 1, start |-> 0, end |-> 0, restarted |-> TRUE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "start", B |-> "parsed"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> FALSE], B |-> [off |-> 0, restarted |-> TRUE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, gino |-> 1, gepoch |-> 0, gcontent |-> <<1>>, exists |-> TRUE]],epoch |-> 1,ino |-> 1,crashes |-> 1,mtime |-> 3,rows |-> {[key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 3,content |-> <<2>>,skipped |-> {},muts |-> 2,mem |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, ino |-> 0, known |-> TRUE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 1, size |-> 0, mtime |-> 2, content |-> <<>>, epoch |-> 1, start |-> 0, end |-> 0, restarted |-> TRUE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "decided", B |-> "parsed"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> TRUE], B |-> [off |-> 0, restarted |-> TRUE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, gino |-> 1, gepoch |-> 0, gcontent |-> <<1>>, exists |-> TRUE]],epoch |-> 1,ino |-> 1,crashes |-> 1,mtime |-> 3,rows |-> {[key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 3,content |-> <<2>>,skipped |-> {},muts |-> 2,mem |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, ino |-> 0, known |-> TRUE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0, start |-> 0, end |-> 0, restarted |-> FALSE], B |-> [ino |-> 1, size |-> 0, mtime |-> 2, content |-> <<>>, epoch |-> 1, start |-> 0, end |-> 0, restarted |-> TRUE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "parsed", B |-> "parsed"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> TRUE], B |-> [off |-> 0, restarted |-> TRUE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, gino |-> 1, gepoch |-> 0, gcontent |-> <<1>>, exists |-> TRUE]],epoch |-> 1,ino |-> 1,crashes |-> 1,mtime |-> 3,rows |-> {[key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 3,content |-> <<2>>,skipped |-> {},muts |-> 2,mem |-> [P1 |-> [off |-> 1, sig |-> <<1>>, rsize |-> 1, rmtime |-> 1, have |-> TRUE, ino |-> 0, known |-> TRUE]],tag |-> FALSE,up |-> TRUE,nextKey |-> 1,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 1, size |-> 1, mtime |-> 3, content |-> <<2>>, epoch |-> 1, start |-> 0, end |-> 1, restarted |-> TRUE], B |-> [ino |-> 1, size |-> 0, mtime |-> 2, content |-> <<>>, epoch |-> 1, start |-> 0, end |-> 0, restarted |-> TRUE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "end", B |-> "parsed"],tries |-> [W1 |-> 0, B |-> 0],evt |-> FALSE,dec |-> [W1 |-> [off |-> 0, restarted |-> TRUE], B |-> [off |-> 0, restarted |-> TRUE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<2>>, rsize |-> 1, rmtime |-> 3, have |-> TRUE, gino |-> 1, gepoch |-> 1, gcontent |-> <<2>>, exists |-> TRUE]],epoch |-> 1,ino |-> 1,crashes |-> 1,mtime |-> 3,rows |-> {[key |-> <<"x", 1>>, rid |-> 2], [key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 3,content |-> <<2>>,skipped |-> {},muts |-> 2,mem |-> [P1 |-> [off |-> 1, sig |-> <<2>>, rsize |-> 1, rmtime |-> 3, have |-> TRUE, ino |-> 1, known |-> TRUE]],tag |-> TRUE,up |-> TRUE,nextKey |-> 2,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 1, size |-> 1, mtime |-> 3, content |-> <<2>>, epoch |-> 1, start |-> 0, end |-> 1, restarted |-> TRUE], B |-> [ino |-> 1, size |-> 0, mtime |-> 2, content |-> <<>>, epoch |-> 1, start |-> 0, end |-> 0, restarted |-> TRUE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "end", B |-> "parsed"],tries |-> [W1 |-> 0, B |-> 0],evt |-> TRUE,dec |-> [W1 |-> [off |-> 0, restarted |-> TRUE], B |-> [off |-> 0, restarted |-> TRUE]],dbC |-> [P1 |-> [off |-> 1, sig |-> <<2>>, rsize |-> 1, rmtime |-> 3, have |-> TRUE, gino |-> 1, gepoch |-> 1, gcontent |-> <<2>>, exists |-> TRUE]],epoch |-> 2,ino |-> 1,crashes |-> 1,mtime |-> 4,rows |-> {[key |-> <<"x", 1>>, rid |-> 2], [key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 4,content |-> <<3>>,skipped |-> {},muts |-> 3,mem |-> [P1 |-> [off |-> 1, sig |-> <<2>>, rsize |-> 1, rmtime |-> 3, have |-> TRUE, ino |-> 1, known |-> TRUE]],tag |-> TRUE,up |-> TRUE,nextKey |-> 2,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 1, size |-> 1, mtime |-> 3, content |-> <<2>>, epoch |-> 1, start |-> 0, end |-> 1, restarted |-> TRUE], B |-> [ino |-> 1, size |-> 0, mtime |-> 2, content |-> <<>>, epoch |-> 1, start |-> 0, end |-> 0, restarted |-> TRUE]]]),
    ([dirty |-> [W1 |-> FALSE],nextIno |-> 2,st |-> [W1 |-> "end", B |-> "end"],tries |-> [W1 |-> 0, B |-> 0],evt |-> TRUE,dec |-> [W1 |-> [off |-> 0, restarted |-> TRUE], B |-> [off |-> 0, restarted |-> TRUE]],dbC |-> [P1 |-> [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 2, have |-> TRUE, gino |-> 1, gepoch |-> 1, gcontent |-> <<>>, exists |-> TRUE]],epoch |-> 2,ino |-> 1,crashes |-> 1,mtime |-> 4,rows |-> {[key |-> <<"x", 1>>, rid |-> 2], [key |-> <<"o", 1>>, rid |-> 1]},nextRid |-> 4,content |-> <<3>>,skipped |-> {},muts |-> 3,mem |-> [P1 |-> [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 2, have |-> TRUE, ino |-> 1, known |-> TRUE]],tag |-> TRUE,up |-> TRUE,nextKey |-> 2,retry |-> [P1 |-> FALSE],snap |-> [W1 |-> [ino |-> 1, size |-> 1, mtime |-> 3, content |-> <<2>>, epoch |-> 1, start |-> 0, end |-> 1, restarted |-> TRUE], B |-> [ino |-> 1, size |-> 0, mtime |-> 2, content |-> <<>>, epoch |-> 1, start |-> 0, end |-> 0, restarted |-> TRUE]]])
    >>
----


=============================================================================

---- CONFIG MnemoIngest_TTrace_1795388460 ----
CONSTANTS
    Family = "offset"
    MaxRids = 3
    MaxMuts = 3
    MaxCrashes = 1
    PW = 9
    Anon = { }
    DropEvents = FALSE
    AllowRotate = TRUE
    AllowTruncate = TRUE
    AllowRewrite = TRUE
    KeepMtime = FALSE
    Alias = FALSE
    Fixes = { "stale" , "regress" }

INVARIANT
    _inv

CHECK_DEADLOCK
    \* CHECK_DEADLOCK off because of PROPERTY or INVARIANT above.
    FALSE

INIT
    _init

NEXT
    _next

CONSTANT
    _TETrace <- _trace

ALIAS
    _expression
=============================================================================
\* Generated on Mon Nov 23 10:03:51 AEDT 2026